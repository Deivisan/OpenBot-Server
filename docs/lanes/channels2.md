---
lane: channels2
status: done
model: Muse Ember 1.1 Free (opencode-go/muse-ember-1.1-free)
session: unknown
updated: 2026-12-09
---

# Lane channels2 — início

Prefixo: `chan_ext` (`go/internal/teamapi/chan_ext.go`, `chan_ext_test.go`).

Objetivo: `channel-attention-v1`, `channel-picture-v1`,
`channel-seen-subtasks-v1`, `channel-task-starts-v1`,
`channel-task-waits-v1` (+ `channel-task-waits-v2` se o pin permitir),
`queue-hold-v1`, `queue-hold-sign-in-v1`, `queue-welcome-v1`.

Pin Bun: `5221b9a222` em `~/Projetos/openbot-0850`.

## Marco: início (2026-12-09)

- Lidos: `AGENTS.md`, `docs/go-migration-prompt.md` (2026-12-09),
  `docs/go-parity-inventory.md` §1/§1.1/§6 (channels + tasks & queue),
  `docs/bun-proposed-capabilities.md` (channels e tasks & queue).
- Skills: `golang-how-to` → `golang-testing`, `golang-error-handling`,
  `golang-concurrency`, `golang-context`.
- Próximo: codecs do pin + Go existente (`channels.go`, `channels_store.go`,
  `channel_settings.go`, `channels_send.go`, `queue_hold.go`, `tasks.go`,
  padrão `usage_credits_routes.go`/`hidden.go`).

## Marco: análise (2026-12-09)

Pin `5221b9a222`, contratos lidos na íntegra:
`channel-attention-v1.ts` (84 l.), `channel-picture-v1.ts` (82 l.),
`channel-seen-subtasks-v1.ts` (43 l.), `channel-task-starts-v1.ts` (33 l.),
`channel-task-waits-v1.ts` (60 l.), `channel-task-waits-v2.ts` (74 l.),
`queue-hold-v1.ts` (40 l.), `queue-welcome-v1.ts` (35 l.).
Todos são *side projections* (`withX`) sobre rotas existentes
(`GET /v1/channels`, `POST /v1/channels/read`, fila) — nenhum tem rota
própria exceto `channel-picture-v1` (`/v1/channels/image`, binária).

Produtor Bun (evidência, fork read-only):
- read page: `src/backend/channel-service.ts:2016-2046` (`page`,
  `startingTaskIds`, `taskWaits:2047`); seen:
  `src/backend/channel-store.ts:671-690` (`withSeenDependencies`);
  rota/visibilidade: `src/main/team-api/route-channels.ts:146-196`
  (`channelReadPage`), `:254-277` (`visibleWaits`).
- picture: `src/main/team-api/route-channels.ts:415-445`
  (`routeChannelImage`, GET/PUT/DELETE binário), store de arquivos
  `src/backend/channel-images.ts:23-67`.
- queue-hold: `src/backend/agent-service.ts:1577-1581` (hook
  `queueHold`), `:7379-7412` (`#providerRestartHold`/`#signInHold` =
  `isReplacingCli`/`awaitsEndpointReload`/`stoppedTurnBlocks`/sign-in
  drain). No Go, `queue.Runtime.SetRestart` (`go/internal/queue/runtime.go`)
  **não tem chamador de produção** (só `queue_test.go`) e não há setter
  de hold `sign-in` → **sem produtor: não anunciar**
  (`queue_hold.go` já documenta; gate de claim já existe e o daemon já
  chama `WithQueueHoldGate`).
- queue-welcome: projeção já existe em `welcome_naming.go`
  (`WithWelcomeNaming` chamado no daemon), mas o produtor
  (`AgentWelcomeDriver.DeliverWelcome`, turns) **não tem chamador**
  (não há rota de criação de agente) → **sem produtor: não anunciar**
  (`WithAgentWelcome` é a linha de ativação futura do coordenador).

## Marco: `chan_ext.go` criado (gofmt ok, sem build — regra write-only)

- `go/internal/teamapi/chan_ext.go`: `WithChanExt(store, deps) []string`
  envolve list/read pós-`WithChannels` (gate por claim via
  `queueHoldPeerHas`; nil = local passa), projeta seen/starts/waits
  (v1/v2) na primeira página da read a partir de
  `ChanExtReadExtras` (assignments da tabela + tasks `running`
  sintetizadas, tabela vence), projeta uiBlocks da read via
  `WithConversationUiBlocks` (strip de facets host-only, fail-open),
  gateia os campos attention da list, e registra os 8 manifest
  entries (5 anunciados com store+handlers; picture/queue-hold×2/
  queue-welcome não-anunciados). Store de arquivos de imagem
  (`ChanExtChannelImages`: write/resolve/remove, assinatura+512KiB,
  URL `openbot-avatar://channel/`) + verbo
  `SetChanExtChannelImage`. Erro de extras nunca derruba a read
  (fail-open + `Logf`).

## Marco: testes escritos + conclusão (2026-12-09)

- `go/internal/teamapi/chan_ext_test.go` (hermético: `t.TempDir()`,
  SQLite real em tmp, sem rede/chaves/userData real; **não executado**
  — regra write-only, o orquestrador roda `go vet`/`go test`):
  - `TestChanExtAnnouncementGating` — sem `WithChannels` nada
    anuncia; com store+handlers anuncia exatamente as 5 e
    `Validate()` passa; picture/queue-hold×2/welcome nunca anunciam;
    store nil anuncia nada.
  - `TestChanExtListAttentionGate` — list com claim traz
    threads/openTasks/lastMessage{author,status}; peer remoto sem
    claim lê o summary base (sem os campos, preview preservado).
  - `TestChanExtReadSeenWaitsStarts` — seenDependencies de task
    waiting via assignments; waits agent-busy (este canal),
    channel-full v1 sem workingAgentIds e v2 com [a1,a2]; gates de
    dependency unsettled e root paused; startingTaskIds via
    assignment `starting`; sem claim nada vaza; página antiga
    (`beforeSequence`) sem os três campos.
  - `TestChanExtWaitsElsewhereAndWorking` — agent-busy em outro
    canal no limite default 1, some com `ChannelTurnLimit=2`;
    agent-working só com o seam `AgentWorking`.
  - `TestChanExtReadUiBlocksProjection` — bloco stored válido
    projeta sem `apiKey`/`location` para quem claimou attention;
    sem claim o `uiBlock` é removido; bloco malformado não derruba
    a read (fail-open, página intocada).
  - `TestChanExtPictureStore` — write/resolve/remove do store de
    arquivos (assinatura, MIME recusado, oversize >512KiB, canal
    errado), `SetChanExtChannelImage` grava/limpa `imageUrl` e
    erra em canal desconhecido.

## Coordinator wiring

Tudo em `go/internal/daemon/daemon.go` (arquivo do orquestrador;
**não editado por esta lane**). Uma linha obrigatória, após
`WithChannels` (hoje em `daemon.go:340-343`, logo depois de
`d.channelStore = channelStore` em `:339`):

```go
// depois de d.router.WithChannels(teamapi.ChannelsDeps{...})
d.router.WithChanExt(d.sqlStore, teamapi.ChanExtDeps{
    Channels: channelStore,
    Logf:     d.logf,
})
```

- `AgentWorking`/`ChannelTurnLimit`: opcionais. Sem eles, waits
  `agent-working` nunca projetam e o limite de canais por agente é
  1 (fallback do Bun sem hook, `channel-service.ts:1189-1191`).
  Ligar depois, se o turns driver expuser busy/limite fiéis:
  `AgentWorking: func(agentID, channelID string) bool { ... }`,
  `ChannelTurnLimit: func(agentID string) int { ... }`
  (o Bun computa `max(1, taskLimit − runningTasks)`,
  `drain-scheduler.ts:514-516`).
- Picture (quando o bridge ganhar seam binário p/
  `/v1/channels/image`): construir
  `teamapi.NewChanExtChannelImages(filepath.Join(d.userData, "avatars", "channels"))`
  no daemon e chamar `WriteChanExt`/`ResolveChanExt` +
  `SetChanExtChannelImage` no REF; anunciar `channel-picture-v1`
  só com a rota binária servindo (flip em `chan_ext.go`, lane do
  coordenador).
- Queue-hold: nada a fiar agora. Quando um lifecycle de provider
  chamar `queue.Runtime.SetRestart/ClearHold` em produção (+ setter
  de hold `sign-in`), anunciar as duas entradas
  (`queue_hold.go` já tem gate + `WithQueueHoldGate` fiado em
  `daemon.go:495`).
- Queue-welcome: nada a fiar agora. Quando a rota de criação de
  agente chamar `DeliverWelcome`, chamar o já existente
  `d.router.WithAgentWelcome(d.turns)` (flip em
  `welcome_naming.go:583-594`).

## Rascunho para `docs/go-migration-prompt.md` (Progresso)

### 2026-12-09 — Channels side-projections (channels2): attention/seen/starts/waits anunciadas a partir do store

- `go/internal/teamapi/chan_ext.go` (+ teste hermético,
  write-only): `WithChanExt` envolve list/read pós-`WithChannels`
  com as projeções `withX` do pin 5221b9a222 gateadas pelo claim
  do peer — attention (list já produzida pelo store; read ganha a
  projeção uiBlocks com strip de facets host-only e remoção p/
  quem não claimou), seen-subtasks e task-starts computados dos
  assignments (linhas Bun-written; DB Go-only lê ausência honesta),
  waits v1/v2 portados de `taskWaits`/`visibleWaits` sobre o
  conjunto mesclado assignments vivos + tasks running do producer
  Go. Anunciadas: `channel-attention-v1`,
  `channel-seen-subtasks-v1`, `channel-task-starts-v1`,
  `channel-task-waits-v1`, `channel-task-waits-v2`.
- Não anunciadas, com entrada de manifesto: `channel-picture-v1`
  (ícone já servido; a rota binária `/v1/channels/image` não cabe
  no Router JSON — lane entrega o store de arquivos
  `ChanExtChannelImages` + `SetChanExtChannelImage` p/ a linha do
  bridge), `queue-hold-v1`/`queue-hold-sign-in-v1` (sem produtor:
  nenhum chamador de produção de `SetRestart`, sem setter de
  sign-in), `queue-welcome-v1` (projeção pronta em
  `welcome_naming.go`; `DeliverWelcome` sem chamador — sem rota de
  criação de agente).
- Wiring no daemon: 1 linha após `WithChannels` (ver
  `docs/lanes/channels2.md`).

## Riscos / divergências honestas

- **Attention anunciada com uiBlocks só de rows stored**: o
  producer Go de mensagens de canal copia só texto do turno
  (`channels_send.go:1086-1104`), então cards uiBlock em canais
  criados pelo Go só aparecem quando a lane do sink ACP alimentar
  as mensagens de canal. A projeção (normalize/strip) está
  completa e testada sobre rows Bun-written; o *conteúdo* do bloco
  segue o gap já registrado da lane uiblocks. Se o orquestrador
  preferir anúncio só com conteúdo Go end-to-end, basta não fiar
  `WithChanExt` (as entradas ficam não-anunciadas).
- **Seen/starts em DB Go-only são sempre vazios**: o
  `ChannelProducer` Go não escreve `projection_channel_assignments`
  (despacha direto, `channels_send.go:869-944`). As projeções são
  fiéis sobre DB escrito pelo Bun (compat P0) e honestas por
  omissão no Go; anunciar assim foi a leitura desta lane —
  sinalizar se o orquestrador preferir gatear seen/starts num seam
  do producer de assignments.
- **Waits aproximam o modelo de assignments do Bun** com tasks
  `running` sintetizadas (a tabela vence quando existe): em DB
  misto, contagens de `channel-full` e a escolha do canal
  `agent-busy` elsewhere (ordem por rowid; o Bun ordena por ranking
  de estado do `agentWork`) podem divergir em casos de borda.
  Rama `resource` cobre só o holder (o older-waiter do Bun precisa
  das queue places em memória do service, que o Go não mantém);
  `usageLimited` é sempre falso (sem produtor no Go — no Bun é
  `#channelHeld`).
- **Fail-open onde o Bun lança**: bloco uiBlock malformado ou
  extras com erro de store servem a página base em vez de falhar o
  RPC (precedente queue-hold). Codec inválido de wait/seen é
  omitido item a item, nunca emitido.
- **List sem claim agora faz strip** dos campos attention para
  peers remotos (antes o Go emitia sempre): é o shape exato do
  sending-mode do Bun e o decoder base do app ignora os extras de
  qualquer forma; peers locais (sem lista de capabilities) seguem
  vendo tudo. Se algum teste/check do orquestrador esperar os
  campos sem claim, este é o ponto a revisar.
- Não verificado por build nesta lane (write-only): `gofmt -w`
  aplicado nos dois arquivos Go novos; o orquestrador roda
  `go vet` + `go test ./internal/teamapi/` no merge.


Go existente vs. contrato:
- attention (list): **já produzido** — `channels_store.go:580-617`
  (`List`: threads via `channelThreads:630`, openTasks via
  `taskCounts:657`, preview com author/status via `lastPreview:718`) e
  `channels.go:236-255` (`channelSummaryWire`). Falta: gate por claim
  do peer + projeção uiBlocks na read (hoje a read serve o raw, que pode
  vazar facets host-only de um bloco Bun-written).
- picture (icon/imageUrl): **já armazenado/servido** (`Channel.Icon/
  ImageURL`, `channels_store.go:75-76`; save valida ícone em
  `channels.go:748-754`). A rota binária `/v1/channels/image` não cabe
  no modelo JSON do Router (sem seam binário no bridge p/ esta rota) →
  store de arquivos + verbo de store entram nesta lane; rota/anúncio
  ficam p/ a linha do coordenador no bridge.
- seen/starts/waits: produtor Bun lê `projection_channel_assignments`
  (tabela já existe no schema Go, `channels_store.go:243-249`, mas o
  `ChannelProducer` Go não escreve assignments — despacha direto:
  `channels_send.go:869-944`). Desenho: computar dos dois lugares —
  assignments quando a tabela tem linhas (DB escrito pelo Bun) e tasks
  `running` sintetizadas como trabalho ativo (DB escrito pelo Go);
  `starting` só existe em assignment Bun (Go nunca está `starting`).
- waits constantes do pin: `CHANNEL_PARALLEL_LIMIT = 2`
  (`ipc-chat-channels.ts:13`), `settled` =
  completed‖(failed∧reply) (`channel-service.ts:4235-4238`,
  prefixo `channel-reply-` em `channel-replies.ts:4`),
  `CHANNEL_WAIT_AGENT_LIMIT = 16`, folder 255
  (`ipc-chat-channels.ts:150-151`).

Decisão de anúncio (regra: rota + produtor real + teste):
- Anunciar com `deps.Channels != nil` + handlers de list/read
  envolvidos: `channel-attention-v1`, `channel-seen-subtasks-v1`,
  `channel-task-starts-v1`, `channel-task-waits-v1`, `channel-task-waits-v2`.
- NÃO anunciar (entrada de manifesto não-anunciada + comentário):
  `channel-picture-v1` (sem seam binário), `queue-hold-v1`,
  `queue-hold-sign-in-v1` (sem produtor), `queue-welcome-v1`
  (projeção pronta, produtor sem chamador).

