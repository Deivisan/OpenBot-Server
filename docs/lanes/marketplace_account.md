---
lane: marketplace_account
status: done
model: muse-ember-1.1-free
session: ses_da3ddcc19ffeA9kuUExYzztsv7
host: pc
updated: 2026-12-09T15:53:42-03:00
---

# Lane marketplace_account — relatório

Objetivo: destravar o wiring de `agent-publish/install/update` exportando
o bearer do account client (`BearerToken`) e montando
`MarketplaceRemoteDeps` sem editar arquivos compartilhados. Só arquivos
novos com prefixo `marketplace_account_` em `go/internal/account/` e
`go/internal/teamapi/`. Não editar `account.go`,
`marketplace_remote_*.go`, `admin.go`, `daemon*.go`, `go.mod`.

## Início (2026-12-09)

- Host: brief manda PC (nproc=16, worktree do PC) → compila/testa focado
  com GOMAXPROCS=4 (`/sys/class/thermal` existe neste PC; vale o brief,
  igual à lane `marketplace_remote`).
- Lido: AGENTS.md; `docs/lanes/marketplace_remote.md` (linhas 1–3 e o
  bloco "Linhas do coordenador" 1–2); `internal/account/account.go`
  (`fetchBearer` privado, linhas 402–418; `State/APIURL` exportados);
  `internal/teamapi/marketplace_remote_client.go`
  (`MarketplaceRemoteTokenSource` = `BearerToken/APIURL/State`, já exige
  o método que esta lane exporta); `marketplace_remote_wiring.go`
  (`MarketplaceRemoteDeps{Account,BaseURL,HTTPClient,Local,AgentSource,
  Skills?,Routines?,Avatar?}` + `RemoteFuncs()` gated signed-in/store/
  source + `MergeRemoteFuncs`); `agent_marketplace_producers.go`
  (`AgentMarketplaceDeps`, `AgentMarketplaceWiring.Attach`);
  `internal/daemon/admin.go:331-341` (construção atual do wiring, sem
  remote funcs) e `:53-66` (`svc.AgentSource` só id+name);
  `internal/daemon/daemon.go` (`Config.Account remote.Account`,
  `d.routines *routines.Store`, `d.sqlStore`, `d.channelStore`).
- Skills: golang-how-to (orchestrator), golang-security,
  golang-testing. Token nunca em log/erro; testes herméticos com
  `httptest` loopback + tokens falsos locais, zero rede real.
- Árvore já contém trabalho untracked de outras lanes (inclusive
  `teamapi/agent_events_final_*`); não tocar neles.

## Desenho

- `go/internal/account/marketplace_account_bearer.go`: método exportado
  `(*Client).BearerToken(ctx) (string, error)` em arquivo novo
  same-package chamando o `fetchBearer` existente. Signed-out (sem
  session token, ou receiver nil) → `ErrSignedOut` sem rede; ctx nil →
  Background. Satisfaz `teamapi.MarketplaceRemoteTokenSource`
  estruturalmente (teamapi não importa account → sem ciclo).
- `go/internal/teamapi/marketplace_account_deps.go`:
  `NewMarketplaceAccountDeps(deps MarketplaceAccountDepsInput) (MarketplaceRemoteDeps, bool)`
  monta cliente conta/store/source/rotinas com gates signed-in
  (typed-nil-safe), e `MarketplaceAccountWiring` com `Attach(router, svc)`
  que injeta os remote funcs só quando ligados e delega ao
  `AgentMarketplaceWiring.Attach` (sem anunciar nada sem produtor real).
- Testes: `marketplace_account_bearer_test.go` (account) e
  `marketplace_account_deps_test.go` (teamapi), herméticos.

## Entrega (2026-12-09)

Arquivos criados (nenhum compartilhado editado):

- `go/internal/account/marketplace_account_bearer.go` (57 linhas):
  `(*Client).BearerToken(ctx) (string, error)` exportado em arquivo
  novo same-package, chamando o `fetchBearer` existente (exchange
  `/v1/auth/access-token` + fallback pro session token). Signed-out
  (sem session token) ou receiver nil → `ErrSignedOut` **sem rede**;
  ctx nil → Background; token vazio pós-exchange → `ErrSignedOut`
  (fail-closed). Asserção compile-time
  `var _ teamapi.MarketplaceRemoteTokenSource = (*Client)(nil)`
  (account já importa teamapi; teamapi nunca importa account → sem
  ciclo). Token nunca em erro/log (erros são sentinelas sem material).
- `go/internal/teamapi/marketplace_account_deps.go` (223 linhas):
  `MarketplaceAccountDepsInput{Account, BaseURL?, HTTPClient?,
  Local, AgentSource?, Skills?, Routines?, Avatar?}`;
  `NewMarketplaceAccountDeps(in) (MarketplaceRemoteDeps, bool)` —
  monta conta/store/source/rotinas e normaliza typed-nils (conta
  `*account.Client` nil, store nil, seams Skills/Avatar tipados-nil
  viram nil puro antes de qualquer chamada) antes dos gates:
  `ok` só com conta `State()=="signed_in"`, cliente construível
  (base URL válida) e `RemoteFuncs()` bindando (store + source).
  `NewMarketplaceAccountAgentSource(store)` deriva o AgentSource
  completo da row (`projection_agents`: id/name/title/description/
  avatarSeed/avatarHue) quando o caller não passa um — substitui o
  bloco 3 do coordenador da lane anterior. `MarketplaceAccountWiring`
  + `NewMarketplaceAccountWiring` + `LocalDeps()` (merge dos 5
  remote funcs só com `RemoteOK`; sem conta, local intacto) +
  `Attach(router, svc)` delegando ao `AgentMarketplaceWiring.Attach`
  (mesma assinatura — a linha de attach do daemon não muda).
- `go/internal/account/marketplace_account_bearer_test.go` (96 linhas):
  3 testes — exchange devolve access token (auth do exchange conferido),
  fallback pro session token em 500, signed-out/nil-receiver/ctx-nil →
  `ErrSignedOut` com **zero requests** ao fake.
- `go/internal/teamapi/marketplace_account_deps_test.go` (266 linhas):
  gates table-driven (nil conta, typed-nil conta sem panic,
  signed-out, sem store, base URL inválida, signed-in completo com
  seams tipados-nil normalizados + merge dos 5 funcs + rotinas
  pass-through), source derivada da row real (SQLite fixture com
  agent_json enriquecido; fantasma → false; store nil/tipado-nil →
  source nil), attach signed-in (anuncia publish/install/update,
  Gate abre, publish e2e pela source derivada com Bearer conferido
  no fake, rota update 200 com rotina do listing persistida no
  `routines.Store` real e bearer fora do body) e attach signed-out
  (nada anuncia, Gate fechado, zero requests mesmo com AgentSource
  setado — regra do gate em `agent_tail_caps.go:793`).

Implementado vs bloqueado:

- ✅ Bearer exportado + cliente montado com gates signed-in honestos
  (sem conta: deps montados para inspeção, `RemoteFuncs` false,
  nada injetado/anunciado — 400 honesto das rotas, como hoje).
- ✅ `agent-publish/install/update` destraváveis só com as linhas do
  coordenador abaixo (conta real signed-in no boot); **não anunciei
  nada nesta lane** — anúncio só acontece no `Attach` do daemon com
  produtor real, via gates existentes (Publisher+`svc.AgentSource`
  p/ publish; Installer+Gate p/ install; updater p/ update).
- ⚠️ Divergências herdadas da lane `marketplace_remote` (não são
  desta lane): seams Skills/Avatar seguem nil (sem instalador de
  skill version remota nem setter de avatar no host — install cria
  perfil sem o payload); source derivada não traz skills/rotinas/
  avatarImage do snapshot (não estão na row — preview/publish
  locais seguem sem eles; rotinas do **apply** de install/update
  funcionam via `d.routines`); `marketplaceSource` não persistido.
- 🔒 Nenhum bloqueio novo: `account.go`/`marketplace_remote_*.go`/
  `admin.go`/`daemon*.go`/`go.mod` intocados (só arquivos novos).

## Linhas do coordenador (admin.go — aplicar A+B juntos)

### A) `svc.AgentSource` completo — linhas 53–66 hoje

antes:

```go
	svc.AgentSource = func(agentID string) (extras.TemplateAgent, bool) {
		raw, found, err := d.sqlStore.Agent(context.Background(), agentID)
		if err != nil || !found {
			return extras.TemplateAgent{}, false
		}
		var parsed struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		}
		if err := json.Unmarshal(raw, &parsed); err != nil || parsed.ID == "" {
			return extras.TemplateAgent{}, false
		}
		return extras.TemplateAgent{ID: parsed.ID, Name: parsed.Name}, true
	}
```

depois (1 linha; `teamapi`/`extras` já importados; **substitui o
bloco 3 da lane marketplace_remote** — mesmo ganho, sem parse inline):

```go
	svc.AgentSource = teamapi.NewMarketplaceAccountAgentSource(d.sqlStore)
```

### B) Wiring do marketplace — linhas 331–341 hoje

antes:

```go
	marketplaceWiring := teamapi.NewAgentMarketplaceWiring(teamapi.AgentMarketplaceDeps{
		Store:           d.sqlStore,
		TailStore:       d.sqlStore,
		Channels:        d.channelStore,
		AgentsRoot:      filepath.Join(d.userData, "agents"),
		HermesLinksPath: filepath.Join(d.userData, "openbot-hermes-imports-v1.json"),
		ImportSpoolDir:  filepath.Join(d.userData, "agent-import-v2-spool"),
	})
	if attachedMarket := marketplaceWiring.Attach(d.router, svc); len(attachedMarket) > 0 {
		d.logf("daemon: agent marketplace attached: %v", attachedMarket)
	}
```

depois (a linha do `Attach` não muda; `account`/`filepath` já
importados; nenhum import novo):

```go
	var marketplaceAccount teamapi.MarketplaceRemoteTokenSource
	if acct, ok := d.cfg.Account.(*account.Client); ok && acct != nil {
		marketplaceAccount = acct
	}
	marketplaceWiring := teamapi.NewMarketplaceAccountWiring(teamapi.MarketplaceAccountDepsInput{
		Account: marketplaceAccount,
		Local: teamapi.AgentMarketplaceDeps{
			Store:           d.sqlStore,
			TailStore:       d.sqlStore,
			Channels:        d.channelStore,
			AgentsRoot:      filepath.Join(d.userData, "agents"),
			HermesLinksPath: filepath.Join(d.userData, "openbot-hermes-imports-v1.json"),
			ImportSpoolDir:  filepath.Join(d.userData, "agent-import-v2-spool"),
		},
		// AgentSource nil: derivado da row do agente (mesmo
		// construtor do bloco A). Routines: produtor real.
		Routines: d.routines,
	})
	if attachedMarket := marketplaceWiring.Attach(d.router, svc); len(attachedMarket) > 0 {
		d.logf("daemon: agent marketplace attached: %v", attachedMarket)
	}
```

Efeito esperado: com conta signed-in no boot, o log ganha
`agent marketplace attached: [... agent-publish-v1 agent-install-v1
agent-update-v1 ...]` (ordem da lista do Attach); signed-out/sem
conta, a lista fica como hoje — nada regressa. Aplicar B sem A
também funciona p/ install/update e pro publish (remote funcs),
mas o preview local do extras segue raso (só id+name).

## Testes executados (PC, 2026-12-09)

```
gofmt -w internal/account/marketplace_account_bearer*.go internal/teamapi/marketplace_account_deps*.go  # ok (gofmt -l limpo)
GOMAXPROCS=4 go build ./internal/account ./internal/teamapi   # BUILD_OK
GOMAXPROCS=4 go vet ./internal/account ./internal/teamapi     # VET_OK
GOMAXPROCS=4 go test ./internal/account -run TestMarketplaceAccount -count=1 -v
# PASS 3/3 (exchange, fallback, signed-out sem rede)
GOMAXPROCS=4 go test ./internal/teamapi -run TestMarketplaceAccount -count=1 -v
# PASS (gates 6/6 subtests, source derivada, attach signed-in, attach signed-out)
GOMAXPROCS=4 go test ./internal/account -count=1   # ok (package inteiro)
GOMAXPROCS=4 go test ./internal/teamapi -run 'TestMarketplaceRemote|TestMarketplaceAccount|TestAgentMarketplace' -count=1  # ok
```

Nota de ambiente: a árvore estava sendo editada ao vivo por outras
lanes (`mcp_signin_oauth.go`, `memory_review_job.go` quebraram o
build por minutos); os comandos focados foram repetidos até ficar
verdes sem tocar em nenhum arquivo alheio — os erros transitórios
eram todos de lanes concorrentes, nenhum dos meus arquivos.

## Rascunho para docs/go-migration-prompt.md (Progresso)

> Lane `marketplace_account` (2026-12-09): bearer do account
> exportado em `go/internal/account/marketplace_account_bearer.go`
> (`BearerToken` sobre o `fetchBearer` existente, signed-out →
> `ErrSignedOut` sem rede, token nunca em erro/log) e montagem das
> `MarketplaceRemoteDeps` em `go/internal/teamapi/marketplace_account_deps.go`
> (`NewMarketplaceAccountDeps` com gates signed-in/store/source e
> normalização de typed-nils, `NewMarketplaceAccountAgentSource`
> derivando o snapshot da row do agente, `MarketplaceAccountWiring.Attach`
> delegando ao wiring existente sem editar compartilhados).
> `agent-publish-v1`/`agent-install-v1`/`agent-update-v1` anunciam
> só com conta signed-in no boot, via 2 blocos do coordenador em
> `daemon/admin.go` (source derivada em `svc.AgentSource` +
> `NewMarketplaceAccountWiring` com `d.routines`). Divergências
> herdadas: seams Skills/Avatar nil, snapshot sem skills/rotinas/
> avatarImage. 7 testes herméticos novos verdes (httptest loopback),
> sem regressão focada em account/teamapi.

## Riscos / divergências honestas

- Anúncio: nada anunciado por esta lane; com A+B e conta signed-in,
  as 3 caps anunciam mesmo com Skills/Avatar nil (precedente da
  lane marketplace_remote — decisão do orquestrador ao aplicar).
- `BearerToken` usa o `fetchBearer` atual (sem cache/retry 401
  estilo Bun `requestAuthorized`): exchange roda por request do
  marketplace (1 POST extra por chamada remota, mesmo comportamento
  dos usos atuais em Register/IssueTicket).
- Source derivada depende dos campos estarem no `agent_json`: rows
  antigas sem description/avatarSeed fazem o publish recusar com
  erro honesto do wiring remoto (sem instruções/seed), não sobem
  template vazio.
- Concorrência na árvore: durante a lane, outras lanes quebraram
  `teamapi` por minutos (arquivos untracked em edição); verde final
  obtido por repetição, sem tocar em arquivo alheio. O gate
  completo do orquestrador é quem valida o conjunto.
