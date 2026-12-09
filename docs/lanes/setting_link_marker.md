---
lane: setting_link_marker
status: done
model: Muse Ember 1.1 Free (opencode-go/muse-ember-1.1-free)
session: unknown
host: pc
updated: 2026-12-09T16:04:21-03:00
---

# Lane setting_link_marker — produtor de setting-link-markers-v1

Host: PC declarado no brief (nproc=16, x86_64; `/sys/class/thermal`
existe neste PC e o script imprimiria `phone` — prevalece o brief,
mesmo precedente de markers_final/markers_wire: compilar/testar
focado). Worktree `/home/deivi/Projetos/OpenBot-Server-worktrees/go`,
branch `go`. Skills: `golang-how-to`, `golang-context`,
`golang-testing`. Fork Bun conferido @ `5221b9a`.

## Objetivo

Destravar `setting-link-markers-v1` implementando o interceptador da
tool `show_setting` e o produtor do marker (títulos/labels), sem
editar compartilhados. Só arquivos novos com prefixo
`setting_link_marker_` em `go/internal/turns/` e `go/internal/teamapi/`.
Não editar `markers_*.go`, `turns.go`, `daemon*.go`, `go.mod`.

## Evidência (Bun @5221b9a)

- Contrato: `packages/contracts/src/team-protocol/setting-link-markers-v1.ts`
  = só a constante `setting-link-markers-v1` (sem rotas próprias).
- IDs/escopos: `packages/contracts/src/setting-links.ts` —
  `SETTING_LINK_ITEM_TYPE_PREFIX="setting-link:"`, `SETTING_LINK_SCOPES`
  (id → `app`|`agent`), `settingLinkEvent` exige author/source
  `system` + status `completed` + id conhecido.
- Produtor: tool-router do Electron,
  `src/backend/agent/openbot-tool-router.ts:2918-2970` — tool
  `show_setting` (`{setting: string}` 1..200, openbot-tools.ts:874):
  trim; se for id exato conhecido, posta via `#postSystemCard`
  (:3778) `{itemType:"setting-link:<id>", text: i18n
  "Showed a setting: {title}.", eventType:"setting.shown",
  detail:{settingId}}` com turnId da chamada, author/source system,
  status completed; se forem palavras, **nada posta** (retorna
  matches de `searchSettingLinks`).
- Títulos/labels: `src/backend/agent/setting-links.ts` —
  `SETTING_LINKS[id] = {title, place, about, words}` verbatim;
  `settingLinkSummary(id)`; `searchSettingLinks` (rank title 3 /
  words 2 / about+place 1, limit 5).
- Marker só visível a peer que reivindicou a capability
  (`request-helpers.ts` markerSupported; espelho Go já existe:
  `RoutinesMarkersMarkerSupported`).

## Estado Go (lido nesta lane)

- `teamapi/rout_ext.go:1558+` já tem prefixo, mapa id→escopo e
  helpers (`RoutExtIsSettingLinkID/Scope/ItemType`) — sem títulos,
  sem produtor (registrado em `markers_final.md`/`markers_wire.md`).
- `markers_final_sink.go` recusa setting-link de propósito;
  `markers_final_attach.go` declara e **nunca anuncia**;
  `conversation.go:59-70` projeta system rows só feedback/memory/
  routine markers.
- Fonte real disponível no Go: o stream ACP já entrega tool calls
  ao host — `acp.ToolCallUpdate{Name, RawInput, Status, ToolCallID}`,
  multiplexado em `turns/uiBlockToolCallSink` (`uiblocks_ext.go:180`,
  já registrado em `turns.go:685`). Precedente direto do observer:
  `UiBlockProducer` (mesma normalização de nome `uiBlockToolName`:
  tira um prefixo `openbot.`/`openbot_`/`openbot/`/`openbot:`/
  `openbot-` e baixa caixa; `uiBlockArgs` decodifica RawInput).
- **Limitação honesta**: o bridge MCP do Go (`connectors/mcp_tools.go`)
  só anuncia as 5 tools `messaging_*` — `show_setting` ainda não é
  chamável pelo agente (mesma situação dos ui-block tools em
  `uiblocks.go`). O observer só dispara com uma tool call real;
  registrar a tool no bridge é linha do coordenador (daemon/
  connectors), junto do sink+projeção+attach, num só commit.

## Desenho (só arquivos novos `setting_link_marker_`)

- `turns/setting_link_marker_titles.go` — tabela verbatim de
  `SETTING_LINKS` (id/title/place/about/words) extraída do fork
  @5221b9a; escopo derivado da regra do Bun (`agent.*` → agent).
- `turns/setting_link_marker.go` — classifier
  (`SettingLinkMarkerClassifyToolCall`: nome normalizado ==
  `show_setting` + arg `setting` string trim 1..200 UTF-16 + id
  exato conhecido; palavras ⇒ não-marca), builder
  (`BuildSettingLinkMarker` → itemType + texto en
  `Showed a setting: {title}.`), `searchSettingLinks` portado,
  `SettingLinkMarkerProducer` (store `InsertMessage`, dedup por
  toolCallID, nunca posta em status `failed`, exige toolCallID)
  e attach no Driver via registry `sync.Map` (precedentes
  `uiBlocksExtState`/`markers_wire`): `AttachSettingLinkMarkerProducer`
  + `ObserveSettingLinkMarkerToolCall(rec, upd)` no-op sem producer.
- `teamapi/setting_link_marker.go` — parser estrito do itemType
  (prefixo + id conhecido), projeção `SettingLinkMarkerProjectRow`
  (espelho de `markersFinalProjectRow`) e attach
  `WithSettingLinkMarkerCapabilities` que anuncia **só** com source
  real (`SettingLinkMarkerSourceReady()` true, typed-nil-safe).
- Testes herméticos nos dois pacotes (fake store, SQLStore temp).

## Marco: início

- Relatório criado; extração verbatim dos títulos e implementação a seguir.

## Arquivos criados (só novos, prefixo `setting_link_marker_`)

- `go/internal/turns/setting_link_marker_titles.go` — catálogo
  verbatim de `SETTING_LINKS` (57 ids: id/scope/title/place/about/
  words), extraído do fork @5221b9a avaliando o módulo Bun
  (title/place/about conferidos campo a campo contra o runtime;
  `words`, não exportado, parseado da mesma tabela e verificado
  pelas probes de busca). Templates `${APP}`/`${AGENT}` já
  resolvidos como `settingLinkSummary` retorna.
- `go/internal/turns/setting_link_marker.go` — classifier
  (`SettingLinkMarkerClassifyToolCall`), builder
  (`BuildSettingLinkMarker`/`SettingLinkMarkerText`),
  `SearchSettingLinkMarkers` (porte fiel de `searchSettingLinks`),
  `SettingLinkMarkerProducer` (post via `InsertMessage`, dedup por
  toolCallID, `failed` nunca posta, rollback em erro de insert) e
  attach no Driver por registry (`AttachSettingLinkMarkerProducer`
  + `ObserveSettingLinkMarkerToolCall`, no-op sem producer).
- `go/internal/turns/setting_link_marker_test.go` — herméticos:
  catálogo × `RoutExtSettingLinkScopes`, builder, classifier
  (16 casos), probes de busca = respostas do Bun @5221b9a,
  producer (fake store) e ponta-a-ponta sobre SQLStore temp.
- `go/internal/teamapi/setting_link_marker.go` — parser estrito
  `ParseSettingLinkMarkerItemType`, projeção
  `SettingLinkMarkerProjectRow` e attach
  `WithSettingLinkMarkerCapabilities` (anuncia só com source real,
  typed-nil-safe via `SettingLinkMarkerSourceReady()`).
- `go/internal/teamapi/setting_link_marker_test.go` — parser,
  projeção (válido + 8 recusas) e attach (sem source/typed-nil/
  not-ready = só def; ready = anuncia exatamente a capability).
- `docs/lanes/setting_link_marker.md` — este relatório.
- Nenhum arquivo existente editado por esta lane; sem `go.mod`.

## Implementado vs. bloqueado

Implementado: classifier/validator completo do ramo `show_setting`
do Bun (nome normalizado `openbot.*`/`openbot_*` + arg `setting`
string trim 1..200 UTF-16 + id exato do catálogo; palavras ⇒ sem
card, como no Bun), builder do marker (itemType + texto verbatim),
catálogo de títulos/labels sem nenhum título fabricado, produtor
real sobre o stream ACP (fonte = tool call observada em
`uiBlockToolCallSink`, mesmo precedente dos ui-block tools),
projeção e attach gated por source real.

Bloqueado só no sentido de fiação: o bridge MCP do Go **não
anuncia `show_setting`** hoje (`connectors/mcp_tools.go` serve só
as 5 `messaging_*`), então o agente ainda não consegue chamar a
tool — o observer está pronto e testado, mas a fonte só dispara
com o registro da tool (linha D do coordenador). Busca por
palavras porta só os setting links: `serverPlaces`/`chatPlaces`
do Bun (sem id, nunca viram marker) não foram portados.

**Anunciada? Não, ainda.** O attach existe e anuncia só com
`SettingLinkMarkerSourceReady()==true` (producer com store); o
daemon não chama nada disto sem as linhas A–D abaixo no mesmo
commit. Sem produtor fabricado: producer sem store = classificar
só, zero posts, zero anúncio (testado).

## Linhas do coordenador (exatas, conferidas no worktree em edição concorrente)

### A. `go/internal/turns/uiblocks_ext.go` — alimentar o observer

Na `uiBlockToolCallSink` (linhas 180-191 atuais), após a linha
`d.ObserveAgentEventsApplyToolCall(rec, upd)`:

```go
                d.ObserveSettingLinkMarkerToolCall(rec, upd)
```

(indentação de 2 tabs, dentro do closure retornado; sem producer
attachado é no-op byte-idêntico.)

### B. `go/internal/teamapi/conversation.go` — projeção

No branch `case "system":` (linhas 59-70 atuais), substituir
`return MarkersWireProjectRow(row)` por:

```go
                if message := SettingLinkMarkerProjectRow(row); message != nil {
                        return message
                }
                return MarkersWireProjectRow(row)
```

### C. `go/internal/daemon/daemon.go` — producer + attach

Após `d.feedbackProducer.AttachFeedbackCardHook(d.emitFeedbackCard)`
(linha 796 atual):

```go
        settingLinkMarkerProducer := turns.NewSettingLinkMarkerProducer(d.sqlStore)
        settingLinkMarkerProducer.AttachSettingLinkMarkerHook(func(agentID, threadID, messageID string) {
                d.logf("daemon: setting-link marker posted agent=%s thread=%s message=%s", agentID, threadID, messageID)
        })
        d.turns.AttachSettingLinkMarkerProducer(settingLinkMarkerProducer)
```

Após o bloco `WithMarkersWire` (linhas 937-939 atuais):

```go
        if announced := d.router.WithSettingLinkMarkerCapabilities(teamapi.SettingLinkMarkerDeps{Source: settingLinkMarkerProducer}); len(announced) > 0 {
                d.logf("daemon: setting-link markers attached: %v", announced)
        }
```

### D. `go/internal/daemon/daemon.go` — tool `show_setting` no bridge MCP (obrigatória no mesmo commit)

Sem isto o agente não chama a tool e a fonte nunca dispara.
Após `mcpTools := svc.Messaging.MessagingMCPTools()` (linha 315
atual) e antes de `d.mcpBridge = mcp.New(...)`, anexar a tool
(append em `mcpTools`; descrição/schema verbatim de
openbot-tools.ts:874; o card é postado pelo observer ACP — este
handler **não** insere mensagem, só responde o resultado):

```go
        mcpTools = append(mcpTools, mcp.Tool{
                Name:        "show_setting",
                Description: "When the user asks how to do something in OpenBot or for a feature, find the setting that does it and show a card that opens it: a row of OpenBot Settings or your agent settings, or the steps of a server action. Only the user changes it. Words return matches; then call again with one id.",
                InputSchema: map[string]any{
                        "type": "object",
                        "properties": map[string]any{
                                "setting": map[string]any{"type": "string", "description": "A setting id from an earlier result, or a few words for the feature, such as dark mode or speech."},
                        },
                        "required": []any{"setting"},
                },
                Call: func(_ context.Context, args map[string]any) (any, error) {
                        setting, _ := args["setting"].(string)
                        setting = strings.TrimSpace(setting)
                        if marker, ok := turns.BuildSettingLinkMarker(setting); ok {
                                next := "The card is in the chat. Its Open button shows the row in your agent settings in the side panel. Tell the user in one sentence where it is; do not describe the card."
                                if marker.Summary.Scope != "agent" {
                                        next = "The card is in the chat. On the OpenBot desktop app, its Open button shows the row in OpenBot Settings of the computer that shows the chat; the web client shows only where it is. Tell the user in one sentence where it is; do not describe the card."
                                }
                                return map[string]any{"status": "shown", "setting": marker.Summary, "next": next}, nil
                        }
                        matches := turns.SearchSettingLinkMarkers(setting, 5)
                        summaries := make([]turns.SettingLinkMarkerSummary, len(matches))
                        copy(summaries, matches)
                        status := "not_found"
                        if len(matches) > 0 {
                                status = "matches"
                        }
                        return map[string]any{"status": status, "matches": summaries}, nil
                },
        })
```

Divergência registrada da linha D vs. Bun: `next` sem os ramos de
canal/`credits.explainer` e sem `serverPlaces`/`chatPlaces` nas
matches (o handler não tem thread/canal no escopo MCP). O marker
em si não muda: o observer posta pelo ACP antes/depois do
resultado, com o mesmo itemType/texto do Bun.

## Testes executados (PC, focado)

```sh
cd go
gofmt -w internal/turns/setting_link_marker*.go internal/teamapi/setting_link_marker*.go
GOMAXPROCS=4 go build ./internal/turns ./internal/teamapi   # OK
GOMAXPROCS=4 go vet ./internal/turns ./internal/teamapi     # OK
GOMAXPROCS=4 go test ./internal/turns -run 'SettingLinkMarker|SearchSettingLink' -count=1 -v  # PASS
GOMAXPROCS=4 go test ./internal/teamapi -run 'SettingLinkMarker|ParseSettingLink' -count=1 -v # PASS
GOMAXPROCS=4 go test ./internal/turns ./internal/teamapi -count=1
# ok turns 1.158s · ok teamapi 4.876s (packages inteiras, sem regressão)
GOMAXPROCS=4 go test ./internal/turns ./internal/teamapi -run 'SettingLinkMarker|SearchSettingLink|ParseSettingLink' -count=1 -race
# ok turns 1.064s · ok teamapi 1.302s
```

Nota honesta: durante a lane, arquivos de lanes concorrentes no
mesmo worktree quebraram o build de testes de `teamapi` duas
vezes (`analytics_schema_attach_test.go` import não usado;
`media_gateway_test.go` aridade) — ambas resolvidas pelos donos;
a bateria final acima é verde nas duas packages. Um erro real
foi pego e corrigido no caminho: colisão de nome
tipo×constructor `SettingLinkMarkerSummary` → constructor virou
`SettingLinkMarkerSummaryByID`.

## Rascunho p/ `docs/go-migration-prompt.md` (Progresso)

> Lane `setting_link_marker`: destrava `setting-link-markers-v1`
> com produtor real. Catálogo verbatim de `SETTING_LINKS` do Bun
> (57 ids, títulos/places/abouts extraídos do fork @5221b9a),
> classifier da tool `show_setting` no stream ACP (nome
> `openbot.*` normalizado + arg `setting` id exato; palavras não
> postam, como no Bun), builder do card system `setting-link:<id>`
> ("Showed a setting: {title}.") e `SettingLinkMarkerProducer`
> com dedup por toolCallID alimentado pelo `uiBlockToolCallSink`;
> projeção `SettingLinkMarkerProjectRow` e attach que anuncia só
> com source pronto (typed-nil-safe). Testes herméticos verdes
> (build/vet/test focados + packages inteiras + race). Falta a
> fiação do coordenador: 1 linha no sink de tool calls, branch na
> projeção system, producer+attach no daemon e o registro da tool
> `show_setting` no bridge MCP (hoje só `messaging_*`) — tudo no
> mesmo commit, senão nada anuncia.

## Riscos/divergências honestas

- **Fonte latente até a linha D**: sem a tool no bridge MCP, o
  observer nunca vê um `show_setting` real (mesma situação dos
  ui-block tools). Anunciar antes disto seria fabricar produtor.
- **Texto do card só em inglês**: Bun renderiza
  `status.agent.settingShown` localizado; o Go não tem seleção de
  locale para cards e os títulos do catálogo são constantes en
  no próprio Bun — só o template difere por idioma.
- **`agent.access`**: o Bun ajusta o `about` do resumo por
  permission levels do chamador (`#settingForCaller`); o marker
  usa só o título, então o card não muda. Afeta apenas o `about`
  do resultado `shown` da linha D (catálogo estático).
- **Postagem no observer, não no handler**: o card posta na
  primeira sighting ACP não-`failed` (pending incluso), que é
  quando a execução da tool começa — espelha o Bun postar dentro
  do handler. Se o handler MCP um dia postar também, haverá
  duplicidade: a linha D acima deliberadamente não posta.
- **Projeção sem gate por peer** (precedente feedback/
  markers_final): peer que não reivindicou a capability ainda
  recebe a linha system com itemType; gate por peer é trabalho
  do coordenador nos encoders.
- **Busca sem server/chat places**: `SearchSettingLinkMarkers`
  cobre só os 57 ids; os ramos `serverPlaces`/`chatPlaces` do
  Bun (sem id, sem card) ficaram fora — afetam só o retorno por
  palavras da tool, nunca o marker.
- Âncoras conferidas com lanes concorrentes editando o mesmo
  worktree (`uiblocks_ext.go` já trocou `ObserveAgentEvents*` →
  `...Apply*` nesta lane): aplicar por snippet, não só por número.
