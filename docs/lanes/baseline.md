---
lane: baseline
status: done
model: muse-ember-1.1-free
session: unknown
updated: 2026-12-09T00:00:00-03:00
---

# Lane baseline — literais baseline/literal/other do Bun proposed

## Objetivo

Fechar (ensure def + announce só com rota+produtor real+teste) os literais
baseline que o Bun propõe em `/v1/compatibility` e o Go não anuncia:
`conversation-pagination`, `direct-messages`, `sidebar-layout`,
`conversation-unread`, `agent-activity`, `agent-analytics`, `host-analytics`,
`agent-runtime-snapshots`, `agent-duplication`, `opencode`, `local-providers`,
`local-providers-v2`, `local-providers-v3`, `open-providers-v1`,
`agent-create-model`, `agent-profile-generation`, `model-scoped-usage`,
`installed-skills`, `queue-window-v1`, `remote-desktop`, `browser-control`,
`hosted-site-event-markers`, `routine-event-markers`,
`routine-run-event-markers`, `member-leave-v1`, `file-request-id-v1`, anexos
`eml-attachments`, `media-attachments`, `zip-attachments`, `mp4-attachments`,
`svg-attachments`, `any-file-attachments`, `remote-desktop-setup` (33).

Método (pin `5221b9a222`, fork `~/Projetos/openbot-0850` read-only):
registry `packages/contracts/src/team-protocol/current.ts:659-695` + consts
`:357-372`; filtro `#servedCapabilities` (`src/main/team-api-server.ts:3595`,
sem case = default announced; único case do grupo:
`remote-desktop-setup` em `:3610-3611`); options headless
(`packages/server-headless/src/main.ts:1088`, sem `remoteScreen`, sem `chat`);
rotas em `packages/contracts/src/team-protocol/team-api-routes.ts` e
`src/main/team-api/route-*.ts`. Depois grep no Go (`go/internal/teamapi` +
attaches do daemon) por handler/produtor de cada rota implicada.

## Arquivos criados

- `go/internal/teamapi/baseline_caps_ext.go` — `WithBaselineCapsExt(store Store) []string`:
  garante as 33 defs (rotas do pin), anexa a rota nova
  `POST /v1/agents/{id}/conversation/unread` e anuncia as 8 verificadas;
  `SQLStore.BaselineMarkConversationUnread` (cursor null) via seam
  `baselineUnreadMarker`. Header com evidência por literal.
- `go/internal/teamapi/baseline_caps_ext_test.go` — 5 testes herméticos
  (detalhe abaixo). Sem build/test executado nesta lane (write-only).
- `docs/lanes/baseline.md` — este relatório.

## Implementado vs adiado

### Anunciadas (8) — rota/produtor real + teste

| Capability | Produtor Go | Evidência pin |
|---|---|---|
| `conversation-pagination` | rota core `GET /v1/agents/{id}/conversation-page` (`tasks.go:159`), anunciada só se handler presente | contrato `v1.ts:1102`; evento `conversation-page` → cap `team-api-server.ts:4246`; página do evento projetada via GET conversation-page `v1.ts:226-228` |
| `conversation-unread` | handler novo + `BaselineMarkConversationUnread` (upsert cursor NULL espelhando `MarkConversationUnreadFrom`) | rota `team-api-routes.ts:112`; gate+handler `route-agent-conversation.ts:81-88`; sem-from → through null `conversation-read-store.ts:168-170` |
| `media-attachments` (mp3/mov), `eml-attachments`, `zip-attachments`, `mp4-attachments`, `svg-attachments`, `any-file-attachments` | REF de upload `POST /v1/attachments` (`remote/rpc.go:136-137`) sobre `files.Store`, cujo `open` valida nome/mime/tamanho/hash sem gate de extensão (`files/files.go:134-160`) — aceita eml/mp3/mov/zip/mp4/svg/qualquer arquivo, def zero-route (precedente `WithAttachmentBinaryREF`, `bridge_binary_facts.go`) | gates de extensão `attachment-handlers.ts:167-178`, `:567-606`; sets `attachment-files.ts:3,7,9,11` |

### Adiadas (25) — def NÃO anunciada no manifesto, com rotas do pin registradas

| Literal | Motivo (evidência) |
|---|---|
| `direct-messages` | rotas `/v1/direct/*` (`team-api-routes.ts:40-46`, `route-direct.ts`) sem chat store no Go; o próprio Bun headless não passa `chat` e as rotas lançam "Direct messages are unavailable." (`team-api-server.ts:3106-3108`) |
| `sidebar-layout` | pin `GET/POST /v1/sidebar-layout{,/actions}` (`team-api-routes.ts:82-85`) inexistentes no Go (layout servido em `/v1/sidebar-folders`, cap própria, + sync `sidebar-layout.v1`); sem emissor de `sidebar-layout-changed` (evento do cap, `team-api-server.ts:4244`) |
| `agent-activity` | marcador do evento `turn-progress` (`team-api-server.ts:4242`); driver Go não emite esse evento |
| `agent-analytics` / `host-analytics` | `GET /v1/agents/{id}/analytics` e `GET /v1/analytics` gated (`route-agents.ts:274`, `:140`), produtores `getAnalytics`/`getHostAnalytics` inexistentes no Go |
| `agent-runtime-snapshots` | eventos `runtime-snapshot`/`runtime-snapshot-request` (`team-api-server.ts:4243`, `v1.ts:11`); Go não emite snapshots |
| `agent-duplication` | `POST /v1/agents/{id}/duplicate` (`v8.ts` duplicateRoute) sem produtor/rota no Go |
| `opencode`, `local-providers`, `local-providers-v2`, `local-providers-v3`, `open-providers-v1` | marcadores de perfil que selecionam o codec de evento do cliente (`eventProtocol`, `team-api-server.ts:4141-4144`: opencode=4, local=5, v2=6, v3=7, open=8; consts `v5.ts:12`, `v7.ts:13`, `v8.ts:12`); host Go serve só opencode e não tem seleção provider-aware — anunciar induziria codec errado |
| `agent-create-model` | flag de codec no create `POST /v1/agents` (`request-helpers.ts:335`); rota de criação inexistente no Go |
| `agent-profile-generation` | `POST /v1/agents/profile/generate` + `/save` gated (`route-agents.ts:165`); sem rotas/produtor no Go |
| `model-scoped-usage` | gateia usage por agente `GET /v1/agents/{id}/usage` (`agent-handlers.ts:561`); rotas de usage baseline ainda não servidas (follow-up registrado em `usage_credits.go`) |
| `installed-skills` | semantic tags (`current.ts:357`) + `GET /v1/agents/{id}/skills`; sem rota nem produtor de tags na codificação de conversa do Go |
| `queue-window-v1` | `queueWindow` apara snapshot por orçamento de bytes (`route-agent-queue.ts:54`, `:165`); snapshots Go sem trim e rota pin `GET /v1/agents/{id}/queue` não servida |
| `remote-desktop` | upgrade desktop `/v1/remote-desktop` (`team-api-routes.ts:20`); facility desktop vendored gated-off no headless (`docs/go-parity-inventory.md:562`); bridge Go recusa egress desktop |
| `browser-control` | marcador de eventos `browser-changed`/`browser-control-changed` (`team-api-server.ts:4245`); Go emite nenhum dos dois (superfície browser é query honesta-vazia em `browser_empty.go`) |
| `hosted-site-event-markers`, `routine-event-markers`, `routine-run-event-markers` | `markerSupported` filtra itens por cap (`request-helpers.ts:213-226`, `team-api-server.ts:2490-2495`); Go sem equivalente e sem produtor de itens hosted-site/routine-{run}-event |
| `member-leave-v1` | `POST /v1/team/leave` 204 (`route-team.ts:71`); Go sem writer de membros |
| `file-request-id-v1` | framing V10 (`webrtc-framing.ts:5`): `files.sendStream` com requestId (`team-webrtc-host-peer.ts:971`); `FileMeta` Go sem campo requestId, correlação por transferId |
| `remote-desktop-setup` | `POST /v1/remote-screen/setup` + `/test` (`route-remote-screen.ts:41-53`); gated-off no Bun headless (sem `remoteScreen`, `team-api-server.ts:3610-3611`) e sem produtor no Go |

## Coordinator wiring

Único ponto — em `go/internal/daemon/daemon.go`, `New`, logo após a linha 559
atual (`d.router.WithBrowserEmpty()`), anexar:

```go
	// Baseline literals (conversation-pagination, conversation-unread +
	// attachment acceptance): announced only with complete producers
	// (see teamapi/baseline_caps_ext.go).
	if announced := d.router.WithBaselineCapsExt(d.sqlStore); len(announced) > 0 {
		d.logf("daemon: baseline capabilities announced: %v", announced)
	}
```

Âncora atual (conferida nesta lane): `daemon.go:559` é
`d.router.WithBrowserEmpty()` seguido do comentário do transporte Telegram.
O `d.files` já existe (`daemon.go:369`) e o glue com o REF de anexos é criado
antes do `Start`, então nenhuma outra linha é necessária. Esperado: +8
capabilities anunciadas; `daemon_test.go` (`TestNewWiresProducers`) deve ser
atualizado pelo coordenador se enumerar contagem/conjunto exato.

## Testes escritos (não executados — write-only)

`go/internal/teamapi/baseline_caps_ext_test.go` (herméticos: `t.TempDir()`,
SQLite em memória de teste via `sqlStoreFixture`, `files.Store` em tmp, fakes):

- `TestBaselineCapsExtAnnouncesOnlyVerified` — (a) as 8 anunciadas estão em
  `Capabilities()`, toda rota de def anunciada tem handler servido e
  `Validate()` passa, conversation-page responde 200; (b) as 25 adiadas não
  aparecem anunciadas mas têm def no manifesto.
- `TestBaselineCapsExtFakeStoreHonestUnread` — sem a seam (fakeStore):
  unread não anuncia e a rota responde 400 honesto (não 404); agente
  desconhecido 404; store nil honesto 400; pagination e anexos anunciam.
- `TestBaselineConversationUnreadMarksAllUnread` — cursor em m3 (0 unread) →
  POST unread → `unreadCount=2`, `throughMessageId=null`, firstUnread=m2;
  idempotente; 404 desconhecido; 400 corpo inválido; gates de peer
  (sem claim 400, protocol<3 400, com claim 200).
- `TestBaselineAttachmentExtensionsAccepted` — para eml/mp3/mov/zip/mp4/svg/bin:
  file-open ack (sem file-cancel), chunk, complete, staged e
  `SaveAttachment` com id — prova do produtor de cada literal de anexo.
- `TestBaselineCapsExtIdempotentReattach` — segundo attach: mesmo anúncio,
  nenhuma def duplicada, `Validate()` verde.

## Riscos / divergências honestas

- Rota `conversation/unread` nova: resposta é o `ReadState` do host (com
  `taskId`), precedente de `agent-threads/read`; o wire Bun é o mesmo menos
  `taskId`. Cursor é por membro via `convMemberID` com fallback
  `memberForThread` (modelo single-user já usado em `MarkRead`).
- Anexos anunciados com def zero-route: `Validate()` não enxerga o REF do
  `remote` (precedente `WithAttachmentBinaryREF`); a verdade do anúncio
  depende de o glue continuar servindo `POST /v1/attachments` — coberto pelo
  teste do `files.Store`, não por teste de transporte (lane do coordinator
  se quiser e2e do REF).
- `conversation-pagination` anuncia pela rota HTTP de página; o evento
  `conversation-page` não é emitido pelo host Go (transporte atual é sync +
  rota). Se o cliente usar a capacidade para esperar o evento, vale
  reavaliar — mas a página paginada em si é servida de verdade.
- Não verificado por build nesta lane (write-only): o coordenador roda
  `gofmt` (limpo) + `go vet` + `go test` após o merge.
