---
lane: browser_view
status: in_progress
model: muse-ember-1.1-free
session: ses_da3f9976dffe15LoUzgzvI6963
host: pc
updated: 2026-12-09T15:17:35-03:00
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

## Marco inicial (15:17)

- Host PC (nproc 16, worktree do PC; thermal dir presente não indica phone aqui).
- Skills carregadas: golang-how-to, golang-testing, golang-safety.
- Lendo: AGENTS.md (já no contexto), inventário §browser, contrato
  `browser-view-v1.ts` no fork @5221b9a, Bun HeadlessBrowserHost (main.ts),
  Go `browser_empty.go`, `browser_tail_*.go`, `daemon/daemon.go`.
