---
lane: browser_view
status: done
model: muse-ember-1.1-free
session: ses_da3f9976dffe15LoUzgzvI6963
host: pc
updated: 2026-12-09T15:45:00-03:00
---

# Lane browser_view

Objetivo: fechar as sub-capabilities de `browser-view-v1` ainda marker/PARTIAL:
`browser-view-frame-point`, `browser-view-clipboard`, `browser-view-cursor`,
`browser-view-viewport`, `browser-view-frame-size`, `browser-view-context-menu`,
`browser-view-page-copy-v1`, `browser-view-dialog-v1`.
Arquivos novos apenas em `go/internal/teamapi/` com prefixo `browser_view_`.
Sem browser/Electron real; sem anunciar capability sem produtor real.

## Leitura (15:2x)

- Inventário §browser: `browser-view-v1.ts` PARTIAL, "all 9 strings
  announced; stream producer answers unavailable". §3: HeadlessBrowserHost
  answers queries honest-empty and refuses actions, so browser-view is
  server-mode scope, not ELECTRON-ONLY.
- Contrato `browser-view-v1.ts` @ fork: 9 capabilities; subcaps são
  negociação por query na URL do stream (`frameAck=1`, `cursor=1`,
  `viewport=WxH`, `frame=WxH`, `menu=1`, `pageCopy=1`, `dialog=1`) +
  mensagens host→cliente (`copied`/`copyTooLarge`, `cursor`,
  `context-menu`, `pageCopied`, `dialog`) e cliente→host
  (`ack`/`paste`/`copy`/`cut`/`dialog`, gating em
  `browserViewInputForHost`). Limites: clipboard 100_000 UTF-16,
  dialog msg 2_000, menu URL 2_048, viewport 320..2560 × 240..2560.
- Bun: `route-browser.ts` sem `browserView` → 404
  "The live browser view is unavailable." (create e delete) antes do
  body; stream sem gateway = 404 residual. `main.ts` headless não
  passa browserView.
- Go hoje: `browser_empty.go` já registra as 3 rotas de sessão com
  404 unavailable e anuncia as 9 strings por fallthrough Bun
  (markers). `daemon.go:764` chama `WithBrowserEmpty()`.
- Desenho desta lane: projeções puras do contrato (query parsers,
  mensagens host, gating de inputs, validações) + seam
  `BrowserViewProducer` + `WithBrowserViewCapabilities` gated:
  sem produtor, defs declaradas e rotas honestas 404 (sem anunciar
  nada novo); com produtor, anuncia só base + subcaps declaradas
  por ele. Não desanuncia o fallthrough do `browser_empty.go`
  (teste existente o fixa; removê-lo é decisão do coordenador).

## Entrega (arquivos)

- `go/internal/teamapi/browser_view_caps.go` (776 linhas): projeções
  puras do contrato `browser-view-v1.ts` para as 8 subcaps + seam
  `BrowserViewProducer` + attach `WithBrowserViewCapabilities`.
  - Queries do stream: `BrowserViewClientAcksFrames` (frame-point),
    `BrowserViewClientWantsCursor`, `BrowserViewClientViewport`
    (320..2560 × 240..2560), `BrowserViewClientFrameSize` (1..9999,
    sem zero à esquerda), `BrowserViewClientWantsContextMenu`,
    `BrowserViewClientWantsPageCopy`, `BrowserViewClientWantsDialog`;
    encoders `BrowserViewViewportQuery` / `BrowserViewFrameSizeQuery`
    (round/clamp/non-finite→1 como no TS). Chaves exportadas como
    `*QueryKey` (colisão com os nomes dos encoders).
  - Host→cliente: cursor (normaliza desconhecido→`default`, 22
    vocabulário), `copied`/`copyTooLarge` (bound 100_000 UTF-16,
    `BrowserViewCopiedForText`), `pageCopied` (não-vazio+bound),
    `dialog` (`alert|confirm`, msg ≤2_000, nil = fechado),
    `context-menu` (projeção canônica: ordem do contrato,
    copy-link só com link, copy-image-address só com imagem,
    ≤32 itens, URL ≤2_048).
  - Cliente→host: `BrowserViewInputForHost` (espelha
    `browserViewInputForHost`: sem frame-point cai `ack` e tira
    `sequence` do pointer; sem clipboard caem paste/copy/cut;
    sem mutar o input do chamador) + construtores validados
    ack/paste/cut/copy/dialog-answer.
  - Sessões: `BrowserViewValidStreamPath` (espelha
    `browserViewStreamSessionId` + bound 8_192; URL absoluta com
    pathname válido aceita, paridade com o decoder TS).
- `go/internal/teamapi/browser_view_test.go` (616 linhas): 13 testes
  herméticos (sem rede/FS/Electron).

## Implementado vs bloqueado

- Implementado: as 8 projeções acima com limites/textos do contrato;
  handlers honestos de sessão (create/delete) com o texto Bun
  "The live browser view is unavailable." (404) sem produtor;
  `WithBrowserViewCapabilities` declara as 9 defs e anuncia **só**
  base + subcaps que o produtor injetado declarar (typed-nil não
  anuncia nem panica; ids desconhecidos ignorados; 201 validado
  por `decodeBrowserViewSessionResponse`, erro do produtor = 500
  mascarado, tabId inválido = 400 "Invalid browser view request.",
  close ausente = 404 "Browser view session not found.").
- Bloqueado/fora de escopo: produtor real (não há Chromium/display
  no host headless — Bun `HeadlessBrowserHost` recusa tudo; nenhum
  `BrowserViewProducer` existe na árvore); transporte do stream
  (upgrade WebSocket não é um `Handler` do frame dispatcher — a
  rota `.../stream` segue 404 unavailable mesmo com produtor).
- **Anúncio**: esta lane **não anuncia nenhuma das 8** em produção
  (sem produtor). Ressalva registrada: `browser_empty.go:277-285`
  já anuncia as 8+base por fallthrough Bun (teste existente fixa);
  removê-lo é decisão do coordenador (linhas abaixo) — com isso as
  subcaps virariam markers gated puros, anunciando só via produtor.

## Linhas do coordenador (daemon.go)

Após `go/internal/daemon/daemon.go:775-777` (âncora:
`if announced := d.router.WithBrowserTailCapabilities(browserTailOpts); len(announced) > 0 {` ... `}`), inserir:

```go
	if announced := d.router.WithBrowserViewCapabilities(teamapi.BrowserViewOptions{}); len(announced) > 0 {
		d.logf("daemon: browser view capabilities announced: %v", announced)
	}
```

Com `{}`: declara defs, rotas 404 honestas, anuncia nada novo.
Quando um `BrowserViewProducer` real existir: `Producer: <produtor>`
anuncia `browser-view` + só as subcaps declaradas por ele.
(Opcional, decisão do coordenador: em `browser_empty.go:277-285`
trocar os 8 `Announced: true` dos markers para `false` para o
anúncio gated desta lane virar a única fonte; hoje mantido por
paridade Bun e pelo teste `TestBrowserEmptyAnnouncesServedOnly`.)

## Testes executados (PC, focado)

```
gofmt -w internal/teamapi/browser_view_caps.go internal/teamapi/browser_view_test.go
GOMAXPROCS=4 go build ./internal/teamapi        # BUILD_OK
GOMAXPROCS=4 go vet ./internal/teamapi           # VET_OK
GOMAXPROCS=4 go test ./internal/teamapi -run 'TestBrowserView' -count=1 -v
# 13/13 PASS (query flags, viewport, frame-size, cursor, clipboard,
# context-menu, dialog, InputForHost ×10, constructors, streamPath,
# attach sem produtor, attach pós-BrowserEmpty, gate com produtor,
# failure modes) — ok 0.011s
GOMAXPROCS=4 go test ./internal/teamapi -run 'TestBrowserView|TestBrowserEmpty|TestBrowserTail' -count=1  # ok
```

Nota: o worktree é compartilhado com lanes paralelas; em rodadas
intermediárias build/vet falharam por arquivos de outras lanes
(`internal/acp/context_session_registry.go`, `workflow_attach_test.go`,
`finished_attach_test.go`) — nenhuma ocorrência em `browser_view_*`;
rodada final verde completa (build+vet+testes acima).

## Rascunho para docs/go-migration-prompt.md (Progresso)

> browser-view-v1 subcaps (lane browser_view): projeções puras do
> contrato (queries do stream, mensagens host copied/cursor/
> context-menu/pageCopied/dialog, gating de inputs ack/clipboard)
> e seam `BrowserViewProducer` com attach gated
> `WithBrowserViewCapabilities` em `teamapi/browser_view_caps.go`
> (+ testes herméticos). Sem produtor real no host (headless sem
> Chromium/display, como o Bun), nada é anunciado por esta lane;
> sessões seguem 404 "The live browser view is unavailable." e o
> stream segue unavailable (sem transporte WS no dispatcher).
> `browser-view-v1` permanece PARTIAL no inventário.

## Riscos/divergências honestas

- Fallthrough do `browser_empty.go` continua anunciando as 8
  subcaps sem produtor (paridade Bun); esta lane não o removeu —
  se o gate do orquestrador exigir "gated puro", aplicar a troca
  opcional nas linhas do coordenador acima.
- Stream WS: create/close reais com produtor, mas frames não
  fluem — anunciar `browser-view` com produtor manteria o PARTIAL
  de inventário até a lane de transporte.
- Mensagens host montadas via map (chaves ordenadas pelo
  `encoding/json`): JSON válido, ordem de chaves irrelevante ao
  parser TS.
- Decoder throws do Bun (500 mascarado) mapeados para 400 nos
  inputs validados da sessão, precedente das lanes Go.

## Marco inicial (15:17)

- Host PC (nproc 16, worktree do PC; thermal dir presente não indica phone aqui).
- Skills carregadas: golang-how-to, golang-testing, golang-safety.
- Lendo: AGENTS.md (já no contexto), inventário §browser, contrato
  `browser-view-v1.ts` no fork @5221b9a, Bun HeadlessBrowserHost (main.ts),
  Go `browser_empty.go`, `browser_tail_*.go`, `daemon/daemon.go`.
