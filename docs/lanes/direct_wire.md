---
lane: direct_wire
status: done
model: muse-ember-1.1-free
session: unknown
host: pc
updated: 2026-12-09T18:40:00Z
---

# direct_wire — relatório final

## Arquivos criados (só novos, prefixo `direct_wire_`)

- `go/internal/teamapi/direct_wire_attach.go` — `DirectWireDeps` →
  `NewChannelTailDirectWiring` → `ChannelTailDirectWiring.Attach`
  (idempotente: upsert method+pattern das 5 rotas direct, ensure do
  def `direct-messages`, anuncia só com store real + schema ok +
  5 rotas servindo; não toca picture/media/file-request);
  adapter de roster `DirectWireMemberRoster` com
  `DirectWireRosterAdapter` (set presente&&!disabled) e
  `DirectWireRosterFunc` (probe); precedência probe explícito >
  roster > nil; builder `ChannelTailDeps()` para quem preferir
  passar ao `WithChannelTailCapabilities`.
- `go/internal/teamapi/direct_wire_events.go` — builder puro
  `DirectWireDirectMessageEvent` (`{type,message,memberIds:[sender,
  recipient]}`), projector por-peer
  `DirectWireProjectDirectMessageForPeer` (#sendToMembers do Bun:
  claim `direct-messages` + membro do par; evento malformado cai
  para todos; não-direct passa), seam `DirectWirePeerEmitter`
  (`*remote.Glue` satisfaz estruturalmente) com guards de typed-nil
  e hooks `DirectWireOnDirectMessage[FromResolver]` /
  emit `DirectWireEmitDirectMessage[FromResolver]` (late-glue).
- `go/internal/teamapi/direct_wire_test.go` — 7 testes herméticos
  (TempDir/fakes, zero rede).

## Implementado vs bloqueado (evidência @5221b9a)

- **Implementado**: fiação completa do que a `channel_tail` deixou
  como seam — store via `DB`/`Store`, `MemberAvailable` via
  probe/roster, evento `team-direct-message` via projector +
  emitter, attach idempotente provado por contagem de rotas/defs.
  Contrato conferido em `team-api-server.ts:3066-3104`
  (#publishDirectMessage/#sendToMembers) e `:3149-3160`
  (#requireDirectRecipient: self400→sender403→recipient404) e no
  validator `ipc-team-host.ts:336-343` (memberIds[0]==sender,
  [1]==recipient).
- **Bloqueado (sem produtor real, nada fabricado)**: roster de
  membros. O host Go não exporta lista de membros (`account` só
  tem `OwnerID()`, `account.go:277`, e importa `teamapi` em
  `identity_writer.go:59` — ciclo se `teamapi` importar `account`;
  o JSON do team store nem parseia `disabled`,
  `identity.go:37-41`). O adapter existe e está testado, mas o
  daemon hoje passa `Roster: nil` → divergência já documentada da
  channel_tail (só self-check + membro autenticado do bridge;
  destinatário fantasma não toma 404). Condição de ativação:
  coordenador exportar membros reais em `account` (passo 3 abaixo).
- **Anúncio**: `direct-messages` anuncia **só** com store real
  (teste `TestDirectWireNoStoreNoAnnounce`: zero, store nil-db,
  typed-nil, roster/emitter-only → nada anunciado, rota 404).

## Linhas exatas do coordenador

Estado atual conferido no worktree: **não** há
`WithChannelTailCapabilities` nem `emitDirectMessage` no daemon;
há `WithChatHistoryCapabilities` (`daemon.go:484-490`) registrando
as 5 rotas direct honest-400. Ordem obrigatória: step 2 da
`channel_tail` → `WithChatHistoryCapabilities` → este Attach
(depois dos dois upserts, senão o chat_history sobrescreve os
handlers reais com honest-400).

1. `go/internal/daemon/events.go` — novo método antes de
   `emitChannelsChanged` (hoje comentário em l.357, função l.359),
   espelhando `emitPendingInput` (l.118):
   ```go
   // emitDirectMessage broadcasts one `team-direct-message` event
   // ({type, message, memberIds}) to the sender/recipient peers
   // that claimed direct-messages (Bun #publishDirectMessage /
   // #sendToMembers, team-api-server.ts:3066-3104). The projector,
   // validation and late-glue resolution live in teamapi
   // (lane direct_wire); without a bridge it logs only.
   func (d *Daemon) emitDirectMessage(event map[string]any) {
       teamapi.DirectWireEmitDirectMessageFromResolver(
           func() teamapi.DirectWirePeerEmitter {
               if d.remoteGlue == nil {
                   return nil
               }
               return d.remoteGlue
           }, event, d.logf)
   }
   ```
2. `go/internal/daemon/daemon.go` — aplicar antes o step 2 do
   relatório `channel_tail` (após `WithConvExt`, l.480 `}` do
   `d.logf("daemon: conv ext attached…")`), **sem** `Direct:`
   (o Attach abaixo é quem liga store+probe+evento; manter
   `Pictures`/`MediaApproval` do step 2 como ele manda). Depois,
   **após** o bloco `WithChatHistoryCapabilities` (l.484-490) e
   **antes** de `d.router.WithThreadExtensions(d.sqlStore)`
   (l.491), inserir:
   ```go
   // Direct messages wiring (lane direct_wire): real store over
   // the shared DB, roster seam (nil = documented divergence, no
   // exported roster producer yet) and the team-direct-message
   // fan-out via emitDirectMessage's resolver twin. After
   // WithChatHistoryCapabilities so the upsert replaces its
   // honest-400 direct handlers.
   directWiring := teamapi.NewChannelTailDirectWiring(teamapi.DirectWireDeps{
       DB: db,
       // Roster: passe teamapi.NewDirectWireRosterAdapter(...)
       // só quando um produtor real de membros existir (passo 3).
       ResolveEmitter: func() teamapi.DirectWirePeerEmitter {
           if d.remoteGlue == nil {
               return nil
           }
           return d.remoteGlue
       },
       Logf: d.logf,
   })
   if announced := directWiring.Attach(d.router); len(announced) > 0 {
       d.logf("daemon: direct messages attached: %v", announced)
   }
   ```
   (`db` é o `*store.DB` de `store.Open(userData)`, daemon.go:175,
   em escopo; `d.logf` é o logger do Daemon.) Alternativa
   equivalente: `OnDirectMessage: d.emitDirectMessage` dentro do
   step 2 via `directWiring.ChannelTailDeps()` — mas o Attach é o
   caminho com schema-check antes de anunciar; se os dois
   entrarem, o Attach (último upsert) vence e não há emissão
   duplicada.
3. Roster real (opcional, passo de ativação — arquivo compartilhado
   do coordenador): exportar em `internal/account` os membros do
   host selecionado (`hosts[].members` de
   `openbot-team-server-v2.json`, com o campo `disabled` do Bun
   TeamMemberSummary) e passar
   `Roster: teamapi.NewDirectWireRosterAdapter(members)` no passo 2.
   Até lá, manter `Roster` omitido (nil).

## Testes executados (PC, focados)

```sh
cd go
gofmt -w internal/teamapi/direct_wire_attach.go internal/teamapi/direct_wire_events.go internal/teamapi/direct_wire_test.go
GOMAXPROCS=4 go build ./internal/teamapi        # BUILD_OK
GOMAXPROCS=4 go vet ./internal/teamapi          # VET_OK
GOMAXPROCS=4 go test ./internal/teamapi -run 'TestDirectWire' -count=1 -v
# --- PASS: TestDirectWireAttachGatesAndEvent (self400/sender403/
#   recipient404+disabled, payload memberIds=[m1,m2], projector)
# --- PASS: TestDirectWireAttachIdempotent (2 attaches, 5 rotas x1,
#   1 def, Validate ok)
# --- PASS: TestDirectWireNoStoreNoAnnounce (zero/nil-db/typed-nil/
#   roster-only/emitter-only → sem anúncio)
# --- PASS: TestDirectWireExplicitProbeWinsOverRoster (+erro→500)
# --- PASS: TestDirectWireResolverHookLateGlue (drop log-only → flui)
# --- PASS: TestDirectWireProjector (17 subcasos)
# --- PASS: TestDirectWireEventBuilderAndEmit (builder, nil/typed-nil)
# --- PASS: TestDirectWireRosterAdapters
# ok  github.com/Deivisan/OpenBot-Server/go/internal/teamapi 0.017s
GOMAXPROCS=4 go test ./internal/teamapi -run 'TestChannelTail|TestChatHistory' -count=1
# ok  ... 0.035s
```

## Rascunho para docs/go-migration-prompt.md (Progresso)

> Lane `direct_wire` (2026-12-09): fiação de `direct-messages`
> completa sem tocar compartilhados — `ChannelTailDirectWiring`
> (attach idempotente pós-`WithChatHistoryCapabilities`, anuncia
> só com store real + schema ok), adapter de roster
> (`DirectWireRosterAdapter`/`RosterFunc` sobre probe/set;
> produtor real de membros ainda não existe no host Go — seam
> pronta, ativação = export em `account`), projector
> `#sendToMembers` + emitter `team-direct-message` via interface
> com resolver late-glue. Testes: `TestDirectWire*` 7/7 PASS
> (gates self/sender/recipient, payload, projector 17 casos,
> idempotência), build/vet limpos. Falta só o coordenador:
> `emitDirectMessage` em `daemon/events.go` + bloco Attach após
> `WithChatHistoryCapabilities` em `daemon.go`.

## Riscos / divergências honestas

- Ordem de attach é load-bearing: Attach antes de
  `WithChatHistoryCapabilities` (daemon.go:484) é sobrescrito
  pelos honest-400 dela; o passo 2 da `channel_tail` no anchor
  antigo dela (após `WithConvExt`) também fica antes dela — o
  Attach pós-chat_history é quem restaura os handlers reais.
- Roster nil (hoje): destinatário fantasma/desabilitado não toma
  404 — mesma divergência já registrada pela `channel_tail`; o
  adapter não fabrica membros para mascará-la.
- `Attach` chama `EnsureSchema` (DB IO) antes do lock e com
  `context.Background()` — é boot-time, mesmo padrão dos stores
  existentes (EnsureSchema preguiçoso a cada op).
- O projector valida `createdAt` como RFC3339 (≤64 UTF-16, verso
  do contrato `isTimestamp`); mensagens gravadas pelo store Go
  usam `nowRFC3339Millis` (RFC3339) e passam; timestamps de outro
  formato aceitos pelo `Date.parse` do Bun cairiam no drop —
  aceitável: evento malformado nunca vaza para peer errado.
