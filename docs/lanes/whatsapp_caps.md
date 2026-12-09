---
lane: whatsapp_caps
status: done
model: opencode-go/muse-ember-1.1-free
session: unknown
updated: 2026-12-09
---

# Lane whatsapp_caps — capabilities whatsapp-read-only-v1 / whatsapp-every-message-v1

## Início (2026-12-09)

Objetivo: fechar as duas capabilities anunciando-as somente se fiéis ao contrato
pinado, com `WithWhatsAppExtraCapabilities(enginePresent bool)` em arquivo novo
(`teamapi/whatsapp_caps.go`), sem editar arquivos compartilhados.

### Evidência do pin (fork `~/Projetos/openbot-0850`)

Contratos **existem** no pin (não é o caso "contrato ausente"):

- `packages/contracts/src/team-protocol/whatsapp-read-only-v1.ts:3-16`
  - `WHATSAPP_READ_ONLY_CAPABILITY = "whatsapp-read-only-v1"` (l.3)
  - rotas: `list=/v1/admin/connectors/whatsapp/read-only`,
    `update=/v1/admin/connectors/whatsapp/read-only/update` (l.5-8)
  - codec list: request `empty`, response
    `fields({numbers: list(number,32)})`, `number={workspaceId: identifier, readOnly: list(string(128),200)}` (l.10,14)
  - codec update: request `fields({workspaceId, senderId: string(128), readOnly: boolean})`, response `empty` (l.11,15)
- `packages/contracts/src/team-protocol/whatsapp-every-message-v1.ts:3-16`
  - análogo: `whatsapp-every-message-v1`, rotas `.../every-message` e `.../every-message/update` (l.5-8)
  - list: request `empty`, response `{numbers: [{workspaceId, everyMessage: string(128)[200]}]}`
  - update: `{workspaceId, groupId: string(128), everyMessage: boolean}` → `empty`

Produtor Bun (mesma semântica do codec):

- `src/main/team-api/route-whatsapp-read-only.ts:15-41` — POST, `requireAdmin`
  (l.23); list ignora o corpo e responde
  `{numbers: accounts.map(a => ({workspaceId, readOnly: senders.filter(readOnly).map(id)}))}` (l.26-32);
  update via `parseSetWhatsAppSenderReadOnlyInput` → `setWhatsAppSenderReadOnly(workspaceId, senderId, readOnly)` → `200 {}` (l.33-40).
- `src/main/team-api/route-whatsapp-every-message.ts:15-43` — análogo com
  `everyMessage`/`groupId`/`setWhatsAppGroupEveryMessage` (l.26-42).
- Sem connectors ou sem a capability no peer: `400 connectorsUnsupported` (ambos, l.21-22).

### Estado Go hoje (divergência de shape nos `list`)

- Rotas já registradas: `go/internal/connectors/routes.go:61` anexa
  `whatsappWiringExtraRoutes(svc.WhatsApp)` (as 4 rotas, paths idênticos ao pin).
- Handlers inferidos em `go/internal/connectors/whatsapp_wiring.go`:
  - header l.50-58 admite shapes inferidos (sem contrato à época).
  - `whatsappWiringReadOnly` (l.644-663): exige `{workspaceId}` e responde
    `{workspaceId, readOnly, senderIds}` — **diverge**: o codec pede request
    `empty` e response `{numbers:[{workspaceId,readOnly}]}`.
  - `whatsappWiringEveryMessage` (l.694-713): idem (`{workspaceId, everyMessage, groupIds}`).
  - updates (l.667-690, l.718-741) aceitam o shape canônico do pin como primeiro
    alias (`senderId`/`readOnly`; `groupId`/`everyMessage`), resposta `{}` = `empty`. Fiéis por superset.
- Nenhuma def no manifesto para as duas caps (`teamapi.go:capabilityDefs` não as
  declara); `connectors.go:18-30` (`WithConnectors`) anuncia só
  `connectors-v1`/`whatsapp-connector-v1`. Logo hoje: servidas, **não anunciadas**
  (inventário `docs/go-parity-inventory.md:371-372` = MISSING no recorte antigo).

### Plano

1. `go/internal/teamapi/whatsapp_caps.go` (novo): constantes das caps, refs
   exatos das 4 rotas, seam `whatsappCapsContractPresent` (evidência do pin
   acima) e `WithWhatsAppExtraCapabilities(enginePresent bool) []string` —
   declara defs via `ensureCapabilityDefLocked`, anuncia via
   `setAnnouncedLocked` somente com contrato presente **e** engine presente;
   sem contrato = no-op; sem engine = defs unannounced. Retorna nomes anunciados.
2. `go/internal/connectors/whatsapp_caps.go` (novo): handlers fiéis ao codec
   (`list` com `emptyBody` → `{numbers:[...]}` de **todas** as contas do
   overview; `update` estrito canônico) + `whatsappCapsExtraRoutes` drop-in.
   Não edita `whatsapp_wiring.go`; o swap de 1 linha em `routes.go:61` vai
   para as linhas do coordenador (anunciar só junto com o swap).
3. Testes herméticos em `teamapi/whatsapp_caps_test.go` (+ shape tests em
   `connectors/whatsapp_caps_test.go` se houver fake reutilizável).

Nenhum arquivo compartilhado será editado; sem compile/test/commit (só gofmt).

## Marco: leitura concluída (2026-12-09)

- Padrão do manifesto confirmado: `ensureCapabilityDefLocked` em
  `teamapi/agent_settings_routes.go:43-62` (merge idempotente de refs) e
  `setAnnouncedLocked` em `teamapi/admin.go:157-163`; modelo de attach em
  `WithAgentInstructions` (`agent_settings_routes.go:89-108`: rotas + ensure +
  announce sob lock, retorna nomes anunciados) e `WithConnectors`
  (`teamapi/connectors.go:18-30`).
- Produtor Go completo para o shape fiel: `WhatsAppOverview.Accounts[i].WorkspaceID`
  (`connectors/whatsapp.go:35-46`), `WhatsAppEngine.Overview` ordenado
  (`connectors/whatsapp_engine.go:727-769`) e getters por workspace
  `ReadOnlySenders`/`EveryMessageGroups` (`connectors/whatsapp_wiring.go:327-363`).
  O `list` fiel = [{workspaceId, readOnly|everyMessage}] para **todas** as contas.
- Âncora do daemon confirmada: campo `whatsAppEngine` em
  `go/internal/daemon/daemon.go:75`; chamada `wireWhatsAppEngine` em
  `daemon.go:582` dentro de `if d.connectors != nil {` (fecha em l.583);
  rotas já anexadas antes via `WithConnectors` (`daemon.go:300`).
- Fake hermético reutilizável: `fakeWhatsAppWiringEngine`
  (`connectors/whatsapp_wiring_test.go:18-190`, mesmo pacote) — os shape tests
  da lane o reusam sem rede/userData.
- Decisão: anunciar **somente junto** com o swap das rotas para os handlers
  fiéis (grupo atômico do coordenador) — `Validate()` prova existência de
  handler, não shape; anunciar sobre os handlers inferidos exporia botão que
  falha (o app manda `{}` no list e recebe `invalid_request`).

## Marco: implementação criada (2026-12-09)

- `go/internal/teamapi/whatsapp_caps.go` — constantes, refs exatos das 4 rotas,
  seam do pin e `WithWhatsAppExtraCapabilities(enginePresent bool) []string`.
- `go/internal/connectors/whatsapp_caps.go` — handlers fiéis ao codec
  (`list`: `emptyBody` → `{numbers:[{workspaceId, readOnly|everyMessage}]}`
  sobre todas as contas do overview; `update`: campos canônicos estritos) +
  `whatsappCapsExtraRoutes` (Admin=true, como o `requireAdmin` do Bun).
  `whatsapp_wiring.go` intocado; handlers antigos ficam compilados até o swap.

## Conclusão (2026-12-09) — status: done (aguarda fiação do coordenador)

Anúncio: **sim, mas só no batch atômico do coordenador** (swap de shape +
chamada no daemon, linhas abaixo). Os contratos existem no pin e são fiéis
ao plano; os handlers hoje servidos (`whatsappWiringReadOnly`/
`whatsappWiringEveryMessage`) **divergem** no `list` (pedem `{workspaceId}` e
respondem shape single-workspace), portanto anunciar sem o swap exporia
rotas que o app não consegue decodificar. Com o swap, as 4 rotas ficam
fiéis ao codec e ao produtor Bun, e o anúncio é seguro.

### Arquivos criados

- `go/internal/teamapi/whatsapp_caps.go` — defs + gate de anúncio com contrato e engine.
- `go/internal/connectors/whatsapp_caps.go` — handlers fiéis ao pin + `whatsappCapsExtraRoutes`.
- `go/internal/teamapi/whatsapp_caps_test.go` — testes do attach/manifesto.
- `go/internal/connectors/whatsapp_caps_test.go` — testes de shape dos handlers fiéis.

### Linhas do coordenador (aplicar 1+2 no mesmo batch, por âncora de snippet)

1. `go/internal/connectors/routes.go:61`
   - antes: `}, whatsappWiringExtraRoutes(svc.WhatsApp)...)`
   - depois: `}, whatsappCapsExtraRoutes(svc.WhatsApp)...)`
2. `go/internal/daemon/daemon.go` — após `d.wireWhatsAppEngine(d.connectors, d.connectors.WhatsApp)`
   (hoje l.582, dentro de `if d.connectors != nil {`), inserir:
   ```go
   		if announced := d.router.WithWhatsAppExtraCapabilities(d.whatsAppEngine != nil); len(announced) > 0 {
   			d.logf("daemon: whatsapp extra capabilities announced: %v", announced)
   		}
   ```
   Nenhuma mudança em `teamapi.go`/`capabilityDefs` (o ensure cria as defs) nem em `go.mod`.

### Testes escritos (não executados; herméticos)

- `teamapi/whatsapp_caps_test.go`: announce com contrato+engine (refs exatas,
  idempotência), declaração sem anúncio sem engine, no-op sem contrato
  (seam flipado e restaurado), `Validate()` falha anunciando sem rotas e
  passa quando as rotas entram.
- `connectors/whatsapp_caps_test.go`: shape `{numbers:[...]}` dos dois lists
  (incl. rejeição do body inferido), updates canônicos estritos (aliases
  inferidos viram `invalid_request`), honest-empty sem engine
  (`{numbers:[]}` + 404 nos updates), tabela das 4 rotas com `Admin=true`.

### Riscos/divergências honestas

- Ordem do batch é load-bearing: `Validate()` não detecta shape, só existência.
- `Admin=true` só nas 4 rotas novas; as irmãs `whatsapp-connector-v1`
  (`routes.go:48-60`) não têm a flag — normalização fica ao coordenador.
- Update com workspace desconhecido = 404 (convenção Go existente); o Bun
  responde o erro genérico do `runCauseEffect`.
- Sem engine, os lists respondem `200 {numbers:[]}` (honest-empty Go) em vez
  do 400 `connectorsUnsupported` do Bun; o anúncio gateado impede o app de
  depender disso.
- Corrida Overview→getter por conta: erro vira lista vazia só naquela entrada.
- Após o swap, `whatsappWiringReadOnly*`/`whatsappWiringEveryMessage*` e os
  helpers de alias em `whatsapp_wiring.go` ficam mortos (compilam e os testes
  antigos seguem verdes); remoção é cleanup opcional do coordenador.
- `whatsapp-connector-v1` permanece fora desta lane (PARTIAL no inventário;
  gate próprio em `WithConnectors`, depende de link real).

### Rascunho para `docs/go-migration-prompt.md` (Progresso)

- whatsapp-read-only-v1 + whatsapp-every-message-v1: contratos conferidos no
  pin (shapes dos lists divergiam dos aliases inferidos); handlers fiéis ao
  codec em connectors/whatsapp_caps.go + anúncio gateado por engine real em
  teamapi.WithWhatsAppExtraCapabilities — aguardando swap de 1 linha em
  routes.go e chamada no daemon após wireWhatsAppEngine (batch atômico).
