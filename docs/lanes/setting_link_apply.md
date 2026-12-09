---
lane: setting_link_apply
status: done
model: Muse Ember 1.1 Free (opencode-go/muse-ember-1.1-free)
session: unknown
host: pc
updated: 2026-12-09T16:10:51-03:00
---

# Lane setting_link_apply — aplicar linhas A–D de setting_link_marker

Host: PC declarado no brief (nproc=16, Ryzen 7 5700G, deivihome;
`/sys/class/thermal` existe neste PC — prevalece o brief, precedente
setting_link_marker). Worktree
`/home/deivi/Projetos/OpenBot-Server-worktrees/go`, branch `go`.
Skills: `golang-how-to`, `golang-context`, `golang-testing`.

## Objetivo

Anunciar `setting-link-markers-v1` aplicando as linhas A–D do
relatório `docs/lanes/setting_link_marker.md`:

- A. observer no sink ACP (`turns/uiblocks_ext.go`);
- B. projeção na conversation (`teamapi/conversation.go`);
- C. producer + attach no daemon (`daemon/daemon.go`);
- D. tool `show_setting` registrada no bridge MCP.

Exceção autorizada: editar só `uiblocks_ext.go`, `conversation.go`,
`daemon.go`, `mcp.go`. Não editar `setting_link_marker_*.go`,
`markers_*.go` nem outros. Sem `go.mod`, sem commit/push.

## Estado lido (início)

- `setting_link_marker.go` (turns): `SettingLinkMarkerProducer`
  com store, dedup por toolCallID, `ObserveACP` via
  `observationFromACP`, attach no Driver por registry
  (`AttachSettingLinkMarkerProducer` /
  `ObserveSettingLinkMarkerToolCall`, no-op sem producer).
- `teamapi/setting_link_marker.go`: parser estrito,
  `SettingLinkMarkerProjectRow` e
  `WithSettingLinkMarkerCapabilities` — anuncia só com source
  ready (typed-nil-safe).
- Âncoras atuais conferidas: sink em `uiblocks_ext.go:180-190`
  (já chama `ObserveAgentEventsApplyToolCall` — preservar);
  branch system em `conversation.go:59-70` (feedback/memory
  antes de `MarkersWireProjectRow` — preservar);
  `feedbackProducer` em `daemon.go:797-798`; bloco
  `WithMarkersWire` em `daemon.go:939-941`;
  `mcpTools := svc.Messaging.MessagingMCPTools()` em
  `daemon.go:317`, shared-tables append em `:324`,
  `mcp.New` em `:326`.
- Ciclo de imports: `turns` já importa `mcp` — `mcp` não pode
  importar `turns`. A tool é montada no daemon (que já importa
  ambos) e registrada na lista do bridge antes do `mcp.New`,
  como nas linhas D aprovadas; `mcp.go` não precisa mudar
  (`Tool`/`New`/`RegisterTools` já existem). Se a aplicação
  exigir o contrário, registro aqui.
- Honestidade do anúncio: o bridge só existe quando
  `newConnectors` sucede (`daemon.go:326` dentro do bloco).
  O attach anunciará só com bridge presente (tool de fato
  registrada) + producer com store — senão seria anunciar sem
  fonte alcançável pelo agente.

## Marco: início

- Relatório criado; aplicando A–D por snippet (não só por número).

## Aplicado (arquivos alterados)

- A. `go/internal/turns/uiblocks_ext.go` (+1): no
  `uiBlockToolCallSink`, após `ObserveAgentEventsApplyToolCall`
  (preservado):
  `d.ObserveSettingLinkMarkerToolCall(rec, upd)`.
- B. `go/internal/teamapi/conversation.go` (+3): no branch
  `case "system":`, após `projectFeedbackCardRow` (preservado) e
  antes de `MarkersWireProjectRow`:
  `if message := SettingLinkMarkerProjectRow(row); message != nil { return message }`.
- C. `go/internal/daemon/daemon.go` (producer): após
  `AttachFeedbackCardHook` (preservado) —
  `turns.NewSettingLinkMarkerProducer(d.sqlStore)` +
  `AttachSettingLinkMarkerHook` (log) +
  `d.turns.AttachSettingLinkMarkerProducer(...)`.
- C. anúncio: após o bloco `WithMarkersWire` (preservado) —
  `WithSettingLinkMarkerCapabilities` com log
  `daemon: setting-link markers attached: %v`.
  **Gate extra de honestidade** vs. snippet original: a source
  só é passada quando `d.mcpBridge != nil`. O bridge só existe
  quando `newConnectors` sucede; sem ele a tool nunca foi
  registrada e anunciar seria fabricar fonte. Com bridge, a
  fonte é completa (producer+observer+tool+projeção).
- D. `go/internal/daemon/daemon.go` (tool): append em
  `mcpTools` após o bloco shared-tables e antes do `mcp.New`,
  snippet verbatim das linhas D aprovadas (description/schema
  de openbot-tools.ts; handler usa
  `turns.BuildSettingLinkMarker`/`SearchSettingLinkMarkers`,
  ramo `shown` com `next` por escopo, palavras ⇒
  `matches`/`not_found`; não insere mensagem — quem posta é o
  observer ACP). Import `strings` adicionado ao daemon.
- `go/internal/mcp/mcp.go`: **não editado** (autorizado, não
  exigido). `turns` já importa `mcp`, então `mcp` não pode
  importar `turns` para montar a tool; o daemon já importa
  ambos e `mcp.New`/`Tool`/`RegisterTools` bastam — nenhuma
  mudança no bridge era necessária.

## Anúncio: SIM, provado com Router real

Programa de prova externo temporário (criado em
`go/cmd/settinglinkproof/`, executado e **apagado**; cópia em
`/tmp/opencode/settinglink_proof/`) chamando
`daemon.New` com `UserData`/`WorkDir` temporários — a mesma
construção de `dumpCapabilities` em
`cmd/openbot-go-hostd/main.go`:

```text
LOG: daemon: setting-link markers attached: [setting-link-markers-v1]
PROOF caps=256 setting-link-markers-v1=true
PROOF bridge: http://127.0.0.1:<porta>/mcp
PROOF tools/list (16): messaging_list_places,...,show_setting,ask_ui,...
PROOF call agent.model -> status=shown setting={id:agent.model scope:agent ...}
PROOF call 'dark mode' -> status=matches matches=[appearance.theme ...]
PROOF call 'zxqvkj' -> status=not_found matches=[]
PROOF PASS
```

Ou seja: `Router().Capabilities()` do daemon real contém
`setting-link-markers-v1` e o bridge MCP real lista
`show_setting` e responde `shown`/`matches`/`not_found`.
(Nota: a 1ª corrida da prova falhou só na expectativa da
própria prova — a query inventada continha termos comuns e
casou de verdade; ajustada, passou.)

## Testes executados (PC, focado — sem `./...`)

```sh
cd go
gofmt -w internal/turns/uiblocks_ext.go internal/teamapi/conversation.go internal/daemon/daemon.go internal/mcp/mcp.go
GOMAXPROCS=4 go build ./internal/turns ./internal/teamapi ./internal/daemon ./internal/mcp  # OK
GOMAXPROCS=4 go vet ./internal/turns ./internal/teamapi ./internal/daemon ./internal/mcp    # OK
GOMAXPROCS=4 go test ./internal/turns -run 'SettingLinkMarker|SearchSettingLink|UiBlock|AgentEvents' -count=1  # ok
GOMAXPROCS=4 go test ./internal/teamapi -run 'SettingLinkMarker|ParseSettingLink|ProjectMessageRow|Conversation' -count=1  # ok
GOMAXPROCS=4 go test ./internal/mcp -count=1  # ok
GOMAXPROCS=4 go test ./internal/turns ./internal/teamapi ./internal/mcp -count=1
# ok turns 1.109s · ok teamapi 4.778s · ok mcp 0.041s
GOMAXPROCS=4 go test ./internal/daemon -count=1  # ok 0.073s
GOMAXPROCS=4 go test ./internal/turns ./internal/teamapi -run 'SettingLinkMarker|SearchSettingLink|ParseSettingLink' -count=1 -race  # ok
```

Diff final: 3 arquivos, +60 linhas (daemon +56, conversation
+3, uiblocks_ext +1); `mcp.go` intacto. Nenhum
`setting_link_marker_*.go`/`markers_*.go` tocado; sem
`go.mod`, sem commit/push. Mudanças concorrentes de outras
lanes no mesmo worktree (`conversation_delta_apply.md`,
`wave-2026-12-09g.md`, `account_caps_proof*`) não foram tocadas.

## Rascunho p/ `docs/go-migration-prompt.md` (Progresso)

> Lane `setting_link_apply`: aplicadas as linhas A–D de
> `setting_link_marker` — observer `show_setting` no
> `uiBlockToolCallSink`, projeção `setting-link:<id>` no branch
> system da conversation, `SettingLinkMarkerProducer` sobre o
> SQLStore anexado ao Driver e tool `show_setting` registrada
> no bridge MCP do daemon. `setting-link-markers-v1` anunciado
> de verdade (provado com `daemon.New` real: Router com 256
> caps contém a capability; `tools/list` do bridge lista
> `show_setting` e `tools/call` responde
> shown/matches/not_found). Gate honesto: sem bridge MCP
> (connectors falhos) o anúncio é suprimido. Build/vet/testes
> focados verdes nas 4 packages (turns, teamapi, daemon, mcp).

## Riscos/divergências honestas

- **Gate por bridge** (desvio mínimo e deliberado do snippet
  C): sem connectors, a capability fica só declarada. No
  caminho normal o bridge existe e o dump a mostra (256 caps).
- **Card posta no observer ACP**, não no handler MCP (como no
  desenho da lane anterior): o handler só responde; se um dia
  ele também postar, haverá duplicidade — dedup é por
  toolCallID no producer, então hoje há exatamente um post.
- **Sem gate por peer na projeção** (herdado da lane anterior):
  peer que não reivindicou a capability ainda recebe a linha
  system; gate por peer é trabalho dos encoders, fora daqui.
- **`next` sem canal/credits e busca sem server/chat places**:
  divergência já registrada na lane `setting_link_marker`;
  não muda o marker.
- **`mcp.go` autorizado mas intocado**: justificativa de ciclo
  acima; se o orquestrador preferir o construtor da tool no
  pacote `mcp` com seam injetada, é refatoração futura sem
  mudança de comportamento.
