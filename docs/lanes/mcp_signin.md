---
lane: mcp_signin
status: done
model: Muse Ember 1.1 Free (opencode-go/muse-ember-1.1-free)
session: ses_da3dd8cb2ffeq9he20tI7P6mEC
host: pc
updated: 2026-12-09T15:54:32-03:00
---

# Lane mcp_signin — máquina OAuth/sign-in de MCP servers

Host: PC (brief do orquestrador; nproc 16; `/sys/class/thermal` existe em
x86 — falso positivo, mesmo achado das lanes mcp_wire/mcp_producers).
Worktree `/home/deivi/Projetos/OpenBot-Server-worktrees/go`, branch `go`,
fork pin `5221b9a`. Build/test focados (GOMAXPROCS=4). Somente arquivos
novos com prefixo `mcp_signin_` em `go/internal/teamapi/`; nada editado em
`mcp_producers_*.go`, `mcp_wire*.go`, `mcp_tail*.go`, `daemon*.go`,
`go.mod`, `bun/`, `rust/` (`internal/mcp` intocado: bridge com token do
agente, não-produtor destas rotas).

## Auditoria (resumo; detalhe nos headers dos arquivos)

Contratos `mcp-sign-in-v1.ts`/`mcp-sign-in-app-v1.ts`: rotas + shapes
`{tabId,result}`, `{redirectUrl,app{clientId,secretSaved,scope}}`.
Bun: `route-mcp-sign-in{,-app}.ts` (gate servers+signIns),
`mcp-host-sign-ins.ts` + `host-sign-in-pages.ts` (1 run/chave,
interrupt no start, resultado guardado 60s, fallback abandoned),
`mcp-oauth-provider.ts` (discovery PRM/AS, registro dinâmico, PKCE,
timeout sign-in 5min / token 10s, chave `#account-`),
`mcp-oauth-store.ts` (envelope selado), `mcp-oauth-redirect-server.ts`
(loopback `/mcp-auth`+`/callback`), textos EN `error.backend.mcpSignIn*`.
Go já tinha produtor+store+flags (`mcp_producers_*`) e o attach
gated; faltava a implementação de `MCPProducersOAuth`.

## Entrega (arquivos)

- `go/internal/teamapi/mcp_signin_oauth.go` (1391 ln) — a máquina:
  `MCPSigninOAuthMachine` implementa `MCPProducersOAuth` completo.
  Discovery PRM (well-known inserido) → AS metadata; cliente =
  app salvo (segredo des-selado na hora) ou registro dinâmico
  RFC 7591 ou erro honesto; PKCE S256 + state crypto/rand;
  seams `MCPSigninBrowserOpener` (+`TabCloser` opcional) e
  `*http.Client` injetável; callback loopback efêmero por fluxo
  ou base fixa (`RedirectBase` → `/mcp-auth`, p/ app salvo);
  troca de código (RFC 8707 `resource`), refresh-on-use,
  revoke best-effort no sign-out; estados pending (tabId,
  result nil) → finished (guardado 60s, tab/listener limpos) →
  forgotten (status abandoned honesto); cancel/timeout/refused/
  metadata/browser viram result com texto EN do Bun (truncado
  em UTF-16 via helper do pacote); ctx do request desanexado
  (`WithoutCancel` + timeout 5min); `Close()` p/ lifecycle.
  Construtor com `Browser=nil` devolve máquina nil (nada
  fabricado); `OAuth()` converte nil-typed em interface nil.
- `go/internal/teamapi/mcp_signin_store.go` (210 ln) — store de
  tokens selado obk1: `openbot-mcp-signin-v1.json` envelope
  `{version:1,servers:{key:sealed}}` 0600 (paridade
  `McpOAuthStore`); dir vazio = memória; dir sem cipher = erro
  de mount (nunca plaintext); envelope corrompido = erro;
  entrada ilegível isolada = signed-out daquela chave.
- `go/internal/teamapi/mcp_signin_attach.go` (196 ln) —
  `(*Router).WithMCPSigninOAuth(deps)`: mesma precedência de
  store/cipher do `WithMCPWire`, constrói a máquina sobre o
  MESMO store instance e delega ao wire com `OAuth=machine`
  (+`Launcher` pass-through, que vira probe pós-sign-in);
  openers de SO `NewMCPSigninExecBrowserOpener` (xdg-open) e
  `NewMCPSigninAndroidIntentBrowserOpener` (`am start VIEW`),
  URL como argv único, validação http/https pré-exec.
- `go/internal/teamapi/mcp_signin_test.go` (770 ln) — 10 testes
  herméticos (abaixo).

## Implementado vs. adiado/bloqueado

Implementado (produtor real, com teste): start/status/cancel/
sign-out/list via produtor existente; discovery, registro
dinâmico, PKCE, callback loopback com state constant-time,
troca/refresh/revoke, persistência selada+reload, timeouts e
cleanup (janela de resultado, tab, listeners, verifier),
erros signed-out honestos (abandoned/cancelled/timedOut/
refused/metadata/no-browser https-only), attach com gates.

Adiados (documentados no header, sem produtor fabricado):
relay deep-link `openbot.run` e clientes built-in do Bun
(sem segundo browser no headless); cadeias multi-issuer do SDK
(1ª metadata válida vence); `toolCount` do pós-sign-in só com
launcher injetado (sem ele: troca real, count 0 não-reivindicado);
`MCPProducersSignInRedirectURL` nil no modo efêmero (sem URI
fixa p/ publicar; app salvo exige `RedirectBase`).

Anunciadas/não: com `Browser` injetado no attach,
`mcp-sign-in-v1` + `mcp-sign-in-app-v1` ANUNCIAM (rota +
produtor real + teste, pair gate do tail) — teste
`TestMCPSigninAttachAnnouncesOnlyWithBrowser/with_browser_opener`.
Sem opener: seguem gated 400 (teste irmão no mesmo caso).
`mcp-accounts-v1`/`mcp-member-access-v1` seguem def-only.

## Linhas do coordenador (daemon — NÃO aplicadas por esta lane)

Âncora atual `go/internal/daemon/daemon.go:835-843` (após
`WithMCPAdmin`; ancorar pelo snippet — outras lanes deslocam):

```go
	// antes:
	d.router.WithMCPAdmin(teamapi.MCPAdminDeps{})
	if announced, err := d.router.WithMCPWire(teamapi.MCPWireDeps{
		UserData: d.userData,
		Roles:    teamapi.MCPWireRolesFunc(d.userData),
	}); err != nil {
		d.logf("daemon: mcp wire unavailable (gated): %v", err)
	} else if len(announced) > 0 {
		d.logf("daemon: mcp wire capabilities announced: %v", announced)
	}
	// depois (substituir o bloco WithMCPWire inteiro):
	d.router.WithMCPAdmin(teamapi.MCPAdminDeps{})
	if announced, err := d.router.WithMCPSigninOAuth(teamapi.MCPSigninOAuthAttachDeps{
		UserData: d.userData,
		// Host Android: opener real do aparelho. Desktop/CI: trocar
		// pelo xdg-open. Browser nil manteria sign-ins gated.
		Browser: teamapi.NewMCPSigninAndroidIntentBrowserOpener(),
		// Launcher: <probe MCP real quando existir; nil = test
		// degradado honesto e toolCount pós-sign-in não
		// reivindicado>. RedirectBase: "http://127.0.0.1:28417"
		// apenas se o coordenador quiser URI fixa p/ app salvo.
		Roles: teamapi.MCPWireRolesFunc(d.userData),
	}); err != nil {
		d.logf("daemon: mcp sign-in mount unavailable (gated): %v", err)
	} else if len(announced) > 0 {
		d.logf("daemon: mcp sign-in capabilities announced: %v", announced)
	}
```

Esperado em log com opener: `[mcp-servers-v1 mcp-access-v1
mcp-sign-in-v1 mcp-sign-in-app-v1]`. ⚠️ Não manter um
`WithMCPWire`/`WithMCPTailCapabilities` vazio depois (re-upsert
gated por cima). `Close()` da máquina é opcional no shutdown
(fluxos são timeout-bound); o attach não o guarda — se o
coordenador quiser lifecycle, construir via
`NewMCPSigninOAuthMachine` e passar `OAuth: machine.OAuth()`
ao `WithMCPWire` com `Store` pré-carregado (via
`LoadMCPWireStore`) em vez do attach.

## Testes executados (PC, focados)

```sh
cd go
gofmt -w internal/teamapi/mcp_signin_*.go            # limpo
GOMAXPROCS=4 go build ./internal/teamapi ./internal/mcp   # rc=0
GOMAXPROCS=4 go vet ./internal/teamapi ./internal/mcp     # rc=0
GOMAXPROCS=4 go test ./internal/teamapi -run 'TestMCPSignin' -count=1
GOMAXPROCS=4 go test ./internal/teamapi -run 'TestMCPSignin|TestMCPWire|TestMCPTail|TestMCPAdmin|TestMCPProducers' -count=1
GOMAXPROCS=4 go test ./internal/teamapi -run 'TestMCPSignin' -count=1 -race
GOMAXPROCS=4 go test ./internal/mcp -count=1
```

Resultado: **PASS** — 10 testes novos (fluxo completo
discovery→registro→callback→troca com AS httptest + fake
browser, selagem em disco+reload, signed-out/cancel, timeout/
refused/wrong-state, browser-failure/metadata, validação
https/stdio, app salvo sem registro, refresh pós-expiry sem
browser, attach anuncia-só-com-opener + rota 200, opener
validação, nil-browser nil-machine), verdes também com `-race`;
vizinhos MCP verdes; `ok teamapi 0.515s/0.552s`, `ok mcp 0.041s`.

Notas de percurso (resolvidas nesta lane): colisões de nome com
helpers pré-existentes do pacote (`truncateUTF16` em
`store.go:332`, `containsString` em `misc_admin_routes.go:264`,
`strPtr` em testes) — reusados os do pacote; cópias removidas.
Quebras transitórias de lanes paralelas (`memory_review_job.go`,
`turns.go`) foram observadas e sanaram sem toque desta lane.

## Rascunho p/ `docs/go-migration-prompt.md` (Progresso)

> Lane mcp_signin (2026-12-09): máquina OAuth real atrás do seam
> `MCPProducersOAuth` — discovery PRM/AS, cliente por app salvo
> (segredo selado) ou registro dinâmico, PKCE S256, browser via
> opener injetável (xdg-open/`am` VIEW), callback loopback
> (efêmero ou base fixa), troca/refresh/revoke, tokens só no
> envelope selado obk1 `openbot-mcp-signin-v1.json`, timeout
> 5min + janela de resultado 60s + cleanup, erros signed-out
> EN do Bun. `WithMCPSigninOAuth` monta store+cipher e delega
> ao `WithMCPWire`: com opener, `mcp-sign-in-v1` +
> `mcp-sign-in-app-v1` anunciam; sem opener, gated honesto.
> 10 testes herméticos (httptest AS + fake browser), build/vet/
> test focados verdes (+race). Falta só a troca do bloco
> `WithMCPWire` no daemon (linhas do coordenador no relatório);
> relay deep-link e clientes built-in do Bun adiados
> documentados.

## Riscos/divergências honestas

- Anunciar com o opener `am`/xdg-open: o produtor é real, mas em
  host sem browser o fluxo falha por chamada com texto honesto
  (`mcpSigninNoBrowser`) — leitura deliberada, mesma do
  `test` sem launcher; o orquestrador pode adiar o anúncio no
  daemon até validar o opener no aparelho.
- Modo efêmero registra redirect `127.0.0.1:<porta aleatória>/
  callback` a cada registro dinâmico: ASs que exigem redirect
  pré-cadastrado recusam (honesto); p/ esses, `RedirectBase`
  fixa + app salvo é o caminho.
- Entrada selada ilegível isolada é descartada no load (Bun a
  preserva verbatim): só corrompe com rotação de chave/edição
  manual — a projeção é signed-out daquela chave, nunca erro
  total se alguma chave lê.
- `SignedIn` é leitura local (paridade Bun): token revogado no
  servidor só vira signed-out no próximo refresh/probe que
  receba `invalid_grant`.
- Nada de rede/segredo real usado nos testes; marcadores
  sintéticos asseridos ausentes de disco e respostas.
