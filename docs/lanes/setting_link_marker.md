---
lane: setting_link_marker
status: in_progress
model: Muse Ember 1.1 Free (opencode-go/muse-ember-1.1-free)
session: unknown
host: pc
updated: 2026-12-09T16:30:00-03:00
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
