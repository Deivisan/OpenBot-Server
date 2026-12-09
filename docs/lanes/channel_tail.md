---
lane: channel_tail
status: done
model: muse-ember-1.1-free
session: ses_da40953e2ffcthgNw3yCokVY32
host: pc
updated: 2026-12-09T18:40:00Z
---

# channel_tail — relatório final

## Arquivos criados (só `go/internal/teamapi/channel_tail_*`)

- `channel_tail_direct_store.go` — store SQL direct-messages sobre as tabelas
  Bun `projection_direct_threads/messages/reads` (migração 0008): threadId
  sha256 do par ordenado, cursor base64url `{version:1,sequence}`, paging
  latest/before/around, send com trim+idempotência por clientMessageId
  (replay do dispatch key do Bun), markRead clampado/monotônico.
- `channel_tail_direct_routes.go` — as 5 rotas `direct-messages`
  (threads/messages/conversation/page/read), gates `#requireDirectRecipient`
  do Bun (self 400 → sender 403 → recipient 404), seam opcional de roster,
  publicação do evento `team-direct-message` via callback.
- `channel_tail_caps.go` — `WithChannelTailCapabilities` (anuncia só com
  produtor), `ChannelTailPictureService` (PUT/DELETE/GET de
  `/v1/channels/image` com semântica Bun 415/400/404 sobre
  `ChanExtChannelImages`+`SetChanExtChannelImage`), gate puro +
  builder de frame `file-request-id-v1`, adapter
  `ChannelTailPendingMediaApproval` sobre o registry de pendentes + muted.
- `channel_tail_test.go` — 6 testes herméticos (`t.TempDir()`, fakes).

## Implementado vs bloqueado (evidência no fork @5221b9a)

- **direct-messages**: store+rotas novos (Bun headless nem liga — opção
  `chat` ausente em `server-headless/src/main.ts`; Go fica à frente nesse
  ponto, producer real = `TeamChatStore` do desktop). ROSTER: Go não tem
  lista de membros; seam `MemberAvailable` opcional — sem ele valem o
  self-check e o membro autenticado do bridge (divergência documentada).
- **channel-picture-v1**: produtor completo em teamapi; transporte binário
  é REF no remote (precedente `bridge_binary.go`) — fiação do coordenador
  abaixo. Def normalizada zero-route só quando anunciada (Validate não vê REF).
- **file-request-id-v1**: gate puro (`protocol>=10` + claim) e frame
  file-open validados; **não anunciado** sem o seam — `webrtc.FileMeta` não
  tem `requestId` e `rpc.go dispatch` nem recebe o requestId/contentType.
- **media-approval-choice-v1**: rotas já existiam (`rout_ext.go`); adapter
  sobre o registry de pendentes entrega ausência honesta (read nulls,
  respond/hold 409) + muted real (`WebhookMiscMediaMuted`). Sem gateway
  credit-media não há oferta — nunca fabricada. Anúncio só com source
  ligado nos dois attaches E rotas servidas.
- **conversation-delta-item-type-v1 / message-client-id-v1**: produtores
  puros já existiam na lane conv2 (`conv_ext.go:1518,1649`) e seguem
  **não anunciados** de propósito: o host Go não emite eventos
  `conversation-delta` e não tem adapter v5–v8 (send idle descarta o
  clientMessageId, `turns.go` `_ = clientMessageID`; sem dedupe
  `userSendKey`). Attach só garante as entradas no manifesto.

## Anunciadas / não

- Anuncia **direct-messages** com `deps.Direct != nil`.
- Anuncia **channel-picture-v1** com `deps.Pictures != nil` (coordenador só
  passa junto da fiação REF).
- Anuncia **file-request-id-v1** só com `deps.FileRequestID != nil`.
- Anuncia **media-approval-choice-v1** só com source + 5 rotas servidas.
- **Não anuncia** conversation-delta-item-type-v1 nem message-client-id-v1.

## Linhas exatas do coordenador

1. `go/internal/daemon/daemon.go` — antes do `WithRoutExt` (~l.434):
   ```go
   mediaApprovalAdapter := &teamapi.ChannelTailPendingMediaApproval{
       Muted: teamapi.WebhookMiscMediaMutedInDir(userData),
   }
   ```
   e no `RoutExtDeps{...}` de `WithRoutExt` (l.434-441) somar
   `MediaApproval: mediaApprovalAdapter,`. Após `turns.New` (l.549):
   `mediaApprovalAdapter.Pending = d.turns`.
2. `go/internal/daemon/daemon.go` — após `WithConvExt` (l.480, `channelStore`
   existe desde l.444):
   ```go
   attachedChannelTail := d.router.WithChannelTailCapabilities(teamapi.ChannelTailDeps{
       Direct:          teamapi.NewChannelTailDirectStore(db),
       OnDirectMessage: d.emitDirectMessage,
       Pictures: &teamapi.ChannelTailPictureService{
           Channels:  channelStore,
           Images:    teamapi.NewChanExtChannelImages(filepath.Join(userData, "avatars", "channels")),
           OnChanged: d.emitChannelsChanged,
       },
       MediaApproval: mediaApprovalAdapter,
       // FileRequestID: só quando as linhas 4-5 entrarem no mesmo lote.
   })
   d.logf("daemon: channel tail attached: %v", attachedChannelTail)
   ```
3. `go/internal/daemon/events.go` — novo `emitDirectMessage(event map[string]any)`
   espelhando `emitPendingInput` (l.118): broadcast via `d.remoteGlue` para os
   membros em `event["memberIds"]` que reivindicaram `direct-messages`
   (Bun `#publishDirectMessage`, team-api-server.ts:3068).
4. `go/internal/remote/rpc.go` — `handleRequest` (l.90) e `dispatch` (l.130):
   enfiar `requestID` e `contentType` do `RPCPayload` na assinatura; em
   `dispatch`, antes do fallthrough ao Router (após o bloco REF de
   attachments, ~l.150), despachar `GET|PUT|DELETE /v1/channels/image` para
   handlers REF novos (ficheiro do coordenador, ex. `remote/channel_image.go`),
   no molde de `instance_binary.go`: gate auth → `svc.ResolveChannelImage`
   (GET: `bridgeBinaryFileResult`) / body staged via `instanceBinaryStagedBody`
   com limite `teamapi.ChanExtAvatarStoredBytes` + `svc.PutChannelImage`
   (PUT) / `svc.DeleteChannelImage` (DELETE); viewer =
   `{HiddenAgents: router.HiddenAgentsSnapshot(), Privileged: !peer.IsRemote() || peer.IsAdmin()}`.
   `Glue.SetChannelTailPictures(svc)` análogo a `SetInstanceBinary` (l.233).
5. `go/internal/teamapi/hidden.go` (l.67, junto de `hiddenSet`): exportar
   `func (r *Router) HiddenAgentsSnapshot() map[string]bool { return r.hiddenSet() }`.
   E em `channels.go` (junto de `channelWire`): exportar
   `func ChannelWireJSON(c *Channel) (map[string]any, error) { return channelWire(c) }`
   para o REF PUT/DELETE responder o `peerChannel` do Bun.
6. file-request-id (mesmo lote, senão não anunciar):
   `go/internal/webrtc/frames.go` l.62-68: somar `RequestID string \`json:"requestId,omitempty"\``
   a `FileMeta`; `go/internal/remote/bridge_binary.go` `bridgeBinaryFileResult`
   (l.137): gravar `meta.RequestID` quando `teamapi.ChannelTailPeerFileRequestID(peer)`
   (só streamed) e emitir o frame `teamapi.ChannelTailFileOpenFrame(...)`
   (sha256 dos bytes) antes dos chunks no `after`; adapter no remote
   implementando `teamapi.ChannelTailFileRequestIDSource` delegando ao gate
   puro, ligado em `ChannelTailDeps.FileRequestID` no passo 2.
7. delta/client-id (condição de ativação, não fazer agora): sink de eventos
   (`daemon/events.go`/`remote/events.go`) aplicar
   `teamapi.ConvExtWithConversationDeltaItemType` ao emitir
   `conversation-delta`; driver (`go/internal/turns/turns.go`
   `_ = clientMessageID`) persistir+dedupe por (sender, clientMessageId) e
   decode estrito nos adapters. Aí remover os dois nomes da lista deferida
   em `channel_tail_caps.go`.

## Testes executados (PC, focados)

```sh
cd go
gofmt -w internal/teamapi/channel_tail_*.go
GOMAXPROCS=4 go build ./internal/teamapi        # BUILD_OK
GOMAXPROCS=4 go vet ./internal/teamapi          # VET_OK
GOMAXPROCS=4 go test ./internal/teamapi -run 'TestChannelTail' -count=1 -v
# --- PASS: TestChannelTailDirectRoundTrip / TestChannelTailDirectMemberGateSeam
# --- PASS: TestChannelTailPictureService / TestChannelTailFileRequestID
# --- PASS: TestChannelTailMediaApprovalAdapter / TestChannelTailDeferredUnannounced
# ok  github.com/Deivisan/OpenBot-Server/go/internal/teamapi 0.024s
GOMAXPROCS=4 go test ./internal/teamapi -run 'TestChanExtPictureStore|TestRoutExtMediaApprovalChoice|TestBaselineCaps|TestConvExt' -count=1
# ok  ... 0.138s
```

Nota: durante a lane apareceu (e sumiu — outra lane corrigiu) um erro
transitório `undefined: memberID` em `channel_tail_direct_routes.go` entre
duas edições; build atual limpo, confirmado acima.

## Rascunho para docs/go-migration-prompt.md (Progresso)

> Lane `channel_tail` (2026-12-09): direct-messages fechado com store SQL
> sobre as tabelas Bun `projection_direct_*` + 5 rotas e teste de round-trip
> (send idempotente por clientMessageId, paging latest/before/around, read
> state); channel-picture-v1 com produtor PUT/DELETE/GET completo em teamapi
> sobre `ChanExtChannelImages` (transporte REF binário = fiação do
> coordenador no remote); file-request-id-v1 com gate puro + frame file-open
> (não anunciado até `FileMeta.requestId` + dispatch enfiar o requestId);
> media-approval-choice-v1 com adapter honesto sobre o registry de pendentes
> + muted real (sem fabricar oferta; anuncia só com source nas duas pontas);
> conversation-delta-item-type-v1/message-client-id-v1 seguem não anunciadas
> (sem emissor de deltas nem adapter v5–v8; produtores puros da conv2).
> `WithChannelTailCapabilities` anuncia só com produtor ligado. Testes:
> `TestChannelTail*` 6/6 PASS, build/vet limpos.

## Riscos / divergências honestas

- Roster de membros inexistente no Go: sem `MemberAvailable`, destinatário
  fantasma não toma 404 (só self/membro vazio são barrados).
- ThreadId direct: ordenação por bytes vs `localeCompare` do Bun — ids
  uuid/ASCII coincidem; ids exóticos gerariam threads distintas entre hosts.
- Cursor/sequence direct: sequência por thread (Bun usa sequence do
  dispatch event-sourced); observável só em revision/readState da thread.
- Erros de validação do send viram 400 (Bun store lançaria Error→500 em
  texto vazio; a rota Bun já barra blank via stringField).
- Picture REF ainda não fiado: até o passo 4, anunciar picture sem REF
  serviria produtor inalcançável — por isso o gate por `deps.Pictures`.
