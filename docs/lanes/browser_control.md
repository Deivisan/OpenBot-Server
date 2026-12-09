---
lane: browser_control
status: done
model: Muse Ember 1.1 Free (opencode-go/muse-ember-1.1-free)
session: ses_da3e200d5ffeG09YGgxIHx7Lhw
host: pc
updated: 2026-12-09T18:47:36Z
---

# browser_control — `browser-control` + `browser-vault-skip-v1` (se faltar)

## Início

- Host PC (brief; nproc 16, worktree do PC — dir thermal presente não indica phone).
- Só arquivos novos `go/internal/teamapi/browser_control_*`. Não editar
  `browser_*.go`, `daemon*.go`, `go.mod`. Sem Electron real.
- Lendo: AGENTS.md, inventário §browser, relatórios browser_view/browser_tail,
  Go `browser_empty.go`/`browser_tail_caps.go`/`baseline_caps_ext.go`/`daemon.go`,
  fork @5221b9a.

## Diagnóstico (fork @5221b9a)

- `browser-control` **existe** e **não é ELECTRON-ONLY** nem módulo `*-v1.ts`
  (por isso não está no inventário §browser, que lista arquivos de módulo):
  é literal bootstrap `["browser-control", ALL_BOOTSTRAP]`
  (`packages/contracts/src/team-protocol/current.ts:660`), está em
  `TEAM_PROTOCOL_V1_CAPABILITIES` (`v1.ts:12`), sem gate especial em
  `#servedCapabilities` (fallthrough = anuncia no Bun headless).
- Face HTTP: `GET /v1/browser/control` (TEAM_API_ROUTES.browser.control,
  `team-api-routes.ts:64`) → codec `GET browser-control`, resposta
  `{sessions: BrowserControlSession[]}` (`ipc-browser.ts:305-319`:
  id/threadId/turnId/callId/tabId|null/action/phase/startedAt + detailAction?
  opcional). Projeção v1/provider-aware descarta `detailAction`
  (`v1.ts:1797-1806`, `provider-aware-codec.ts:1921-1938`); validador
  `isV1BrowserControl` (`v1.ts:2424+`): identificadores 1..128 UTF-16,
  tabId null|identifier, action no enum de 12, phase acting|waiting,
  startedAt timestamp ≤64 parseável.
- Rota Bun (`route-browser.ts:121-123`): `json(200, visibleControlState(
  browser.getControlState(), hidden))` — filtra sessões de tabs hidden
  (privada/bloqueada, não-admin); tabId null sempre visível.
- Produtor Bun headless: `HeadlessBrowserHost.getControlState()` =
  `{sessions: []}` (`headless-browser-host.ts:69-71`) — produtor real
  honesto-vazio. Produtor Electron: `BrowserControlSessions`
  (`browser-control-sessions.ts`, por thread:turn, acting→waiting 1200ms),
  mapeamento tool→action (`browser-control.ts`).
- Face evento: `browser-changed` e `browser-control-changed` mapeam para a
  capability `browser-control` (`team-api-server.ts:4245`); `#eventFor`
  filtra hidden igual à rota. Headless nunca emite (`onControlChanged` no-op).
- Go hoje: `browser_empty.go:184,497-500` já serve `GET /v1/browser/control`
  hard-coded `{sessions:[]}` 200 **sem Capability e sem anúncio** →
  MISSING no dump. `baseline_caps_ext.go:322` declara o def unannounced
  sem refs (diagnóstico lá só viu a face evento). Nenhum emissor de
  `browser-changed`/`browser-control-changed` no Go.
- `browser-vault-skip-v1`: projeção (`vault_skip_browsing.go`) + gate
  (`BrowserTailVaultSkipProducer`, browser_tail) existem; registry/bridge
  (`browser_secret_*`) carregam vaultSkip nos wires, mas o produtor em
  produção é `BrowserSecretFinalHeadlessProducer` (Available=false), nada
  registra entries — **produtor ainda falta**. Esta lane entrega o adapter
  do gate sobre o bridge; anúncio só com produtor vivo (não anuncia hoje).

## Desenho

- `WithBrowserControlCapabilities(BrowserControlOptions)`: registra/substitui
  `GET /v1/browser/control` com handler sobre seam `BrowserControlProducer`
  (default honesto-vazio = produtor headless), validação v1 antes de servir,
  ordenação por startedAt, filtro hidden (respeita CanAdministerServer),
  def com a ref da rota + **anuncia** (rota+produtor+teste; paridade com o
  fallthrough Bun headless).
- Puras: tipos/validador do estado, projeção v1 (sem detailAction),
  `VisibleBrowserControlState`, builders de evento + mapa evento→capability,
  mapeamento tool→action/detail (produtor futuro).
- Vault-skip: `BrowserControlVaultSkipProducerFor(bridge)` implementa
  `BrowserTailVaultSkipProducer` (Available && HasVaultSaver).

## Marcos

- (início) relatório criado; diagnóstico acima.
- (código) `browser_control_caps.go` + `browser_control_test.go` escritos.
- (gate) 1ª rodada: handler devolvia `[]byte` marshaled (base64 no
  dispatcher) e um teste usava action `press` (detail-only). Corrigido na
  origem: `Result.Body` = objeto estado; action do teste = `key`.
- (testes) verde no worktree (comandos abaixo).

## Final

### Arquivos criados

- `go/internal/teamapi/browser_control_caps.go` — estado/sessão validados
  (identificadores 1..128 UTF-16, enums 12+13, fases, timestamp ≤64),
  projeção v1 sem detailAction, filtro hidden, ordenação startedAt,
  seam `BrowserControlProducer` + `BrowserControlEmptyProducer`
  (headless), attach `WithBrowserControlCapabilities` (anuncia), builders
  de evento `browser-control-changed` + mapa evento→capability,
  mapeamento tool→action/detail (produtor futuro), adapter do gate
  `browser-vault-skip-v1` sobre o bridge de secret.
- `go/internal/teamapi/browser_control_test.go` — 11 testes herméticos
  (fakes em memória, sem rede/FS/Electron).

### Implementado vs bloqueado

- `browser-control`: **implementado e anunciado pelo attach** — rota
  `GET /v1/browser/control` real sobre o produtor honesto-vazio (o mesmo
  do Bun headless), validação antes de servir (inválido = 500 mascarado),
  filtro `visibleControlState` (admin bypassa), teste hermético. Paridade
  com o fallthrough Bun (anuncia sem produtor de eventos no headless).
- Produtor de sessões não-vazio / eventos `browser-changed` +
  `browser-control-changed`: **bloqueado** — exige host de browser real
  (tool calls) que não existe no Go nem no Bun headless. Builders e
  mapeamentos puros entregues como seam; nenhum emissor fiado.
- `browser-vault-skip-v1`: gate adapter entregue
  (`BrowserControlVaultSkipProducerFor`); **não anunciado** — em produção
  o bridge é headless (`Available=false`), nenhum hold é registrado.
  Vira automaticamente quando um produtor vivo + saver existirem.

### Linhas do coordenador (daemon.go)

Após `go/internal/daemon/daemon.go:850` (`d.router.WithBrowserEmpty()`),
antes do bloco browser-tail (âncora linhas 850-853):

```go
	d.router.WithBrowserEmpty()
	// Browser control (lane browser_control): GET /v1/browser/control
	// over the honest-empty producer; announces browser-control.
	if announced := d.router.WithBrowserControlCapabilities(teamapi.BrowserControlOptions{}); len(announced) > 0 {
		d.logf("daemon: browser control capability announced: %v", announced)
	}
```

Opcional (vault-skip; hoje no-op com o bridge headless), dentro do bloco
do vault após `daemon.go:1033-1035` (`WithBrowserSecretVaultFinal`),
repassando o mesmo store para não degradar remote-chat-content:

```go
		if announced := d.router.WithBrowserTailCapabilities(teamapi.BrowserTailOptions{
			RemoteChatContent: browserTailStore,
			VaultSkipProducer: teamapi.BrowserControlVaultSkipProducerFor(d.browserSecretBridge),
		}); len(announced) > 0 {
			d.logf("daemon: browser tail (vault-skip) announced: %v", announced)
		}
```

Sem edição em `baseline_caps_ext.go`: o attach mescla a ref da rota no
def deferido (`ensureCapabilityDefLocked`) e anuncia; limpar a nota
stale em `baseline_caps_ext.go:147-151,322` é opcional do coordenador.

### Testes executados (worktree, PC)

```
cd go
gofmt -w internal/teamapi/browser_control_caps.go internal/teamapi/browser_control_test.go
GOMAXPROCS=4 go build ./internal/teamapi   # BUILD_OK
GOMAXPROCS=4 go vet ./internal/teamapi     # VET_OK
GOMAXPROCS=4 go test ./internal/teamapi -run TestBrowserControl -count=1 -v
# PASS ok 0.010s (11 testes: empty producer, attach anuncia+serve vazio
# pós-BrowserEmpty, typed-nil fallback, estado ordenado com detailAction,
# inválido/erro = 500 mascarado sem vazar marker, filtro hidden
# membro×admin + projeção pura, validação ×19 subcasos, projeção v1,
# evento+mapa, tool mapping ×29+15, gate vault-skip)
GOMAXPROCS=4 go test ./internal/teamapi -run 'TestBrowserControl|TestBrowserEmpty|TestBrowserTail|TestRestoreBrowserVaultSkip|TestDeclareBrowserVaultSkip' -count=1
# ok 0.027s (sem regressão nas lanes vizinhas)
```

Nota: rodada intermediária no worktree compartilhado falhou o setup por
arquivo untracked de lane vizinha (`marketplace_remote_test.go`, cycle
via `internal/account`); prova inicial em cópia isolada em /tmp, rodada
final verde direto no worktree.

### Rascunho p/ docs/go-migration-prompt.md (Progresso)

> `browser_control`: `browser-control` (literal ALL_BOOTSTRAP, fora do
> inventário §browser por não ser módulo *-v1) fechado — rota
> `GET /v1/browser/control` sobre seam com produtor honesto-vazio,
> validação v1 dos campos, filtro hidden de tabs e anúncio gated pelo
> attach `WithBrowserControlCapabilities` (`teamapi/browser_control_caps.go`
> + testes). Eventos `browser-changed`/`browser-control-changed` ficaram
> como builders puros (sem emissor até existir host de browser real).
> `browser-vault-skip-v1`: adapter do gate sobre o bridge de secret
> (`BrowserControlVaultSkipProducerFor`); segue não anunciada com o
> produtor headless, vira com produtor vivo + vault saver.

### Riscos/divergências honestas

- Anúncio apoia-se na face HTTP (completa no headless, como no Bun);
  a face evento continua sem produtor — se a régua exigir emissor de
  eventos para DONE, tratar como PARTIAL até a lane do host de browser.
- Timestamp: validador aceita RFC3339/RFC3339Nano (forma do
  `toISOString()`); strings Date.parse-áveis não-ISO não passam.
- `act` repassa `args.action.type` verbatim (espelho do Bun): um
  produtor futuro que monte action fora do enum é barrado na validação
  do handler (500 mascarado), nunca servido inválido.
- Filtro hidden depende de `HiddenTab` do coordenador quando houver
  produtor real; hoje o estado é sempre vazio (filtro no-op).
