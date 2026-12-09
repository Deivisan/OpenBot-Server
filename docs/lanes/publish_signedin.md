---
lane: publish_signedin
status: done
model: muse-ember-1.1-free
session: unknown
host: pc
updated: 2026-12-09T00:00:00-03:00
---

# publish_signedin — agent-publish/install/update gated por conta signed-in

Objetivo: provar/garantir que `agent-publish-v1`, `agent-install-v1` e
`agent-update-v1` anunciam quando existe conta signed-in + marketplace remoto,
e ficam gated sem conta. Só arquivos novos `publish_signedin_` em
`go/internal/teamapi/`. Fakes de account/token/http, sem rede/token real.
Sem produtor fabricado.

## Início (2026-12-09)

- Host: PC declarado na tarefa (nproc=16, x86_64 deivihome; `/sys/class/thermal`
  existe neste PC também, então o teste simples acusaria phone — vale a
  declaração da tarefa + uname).
- Inventário (§4/§6/§11): `agent-publish-v1` PARTIAL announced?/served-unannounced,
  "Publisher seam absent", fora do dump; `agent-install-v1` PARTIAL gated-off
  (`extras/service.go:112`); `agent-update-v1` PARTIAL gated-off (sem âncora).
  §11: "sign-in sibling residual", "marketplace account attach (import/hermes DONE)".
- A investigar: `extras/service.go` (Publisher/Installer/Updater seams),
  `agent_marketplace_producers.go`, conta em `internal/account`, como as
  capabilities são anunciadas (teamapi caps), e a semântica no fork Bun
  (`~/Projetos/openbot-0850`): quando o Bun anuncia publish/install/update.

## Leitura concluída (evidência)

- Cadeia já existe e está fiada no daemon:
  `account.Client.BearerToken/APIURL/State` (account/marketplace_account_bearer.go:30,57,
  assert `teamapi.MarketplaceRemoteTokenSource`) →
  `NewMarketplaceAccountDeps` (marketplace_account_deps.go:88, gate
  `State()=="signed_in"` + client + store + source) →
  `MarketplaceRemoteDeps.RemoteFuncs` (marketplace_remote_wiring.go:145) →
  `AgentMarketplaceWiring.Attach` (agent_marketplace_producers.go:983: injeta
  Publisher/Installer/Updater, abre `svc.Gate` só com installer completo,
  re-decide via `WithAgentTailCapabilities`).
- Daemon já chama no boot: `daemon/admin.go:325-343` (só injeta se
  `cfg.Account` for `*account.Client`); `cmd/.../main.go:168` só injeta a
  conta quando `State()=="signed_in"` no Load. Ou seja: **sign-in depois do
  boot não anuncia até restart/re-Attach** — não há produtor de evento de
  sign-in; documentar, não fabricar.
- Gate por request também existe: `MarketplaceRemoteClient.bearer`
  (marketplace_remote_client.go:186) recheca `Enabled()` a cada chamada;
  signed-out → `ErrMarketplaceRemoteSignedOut`, nenhuma request sai.
- Fork (read-only): `src/main/agent-template-service.ts:196,379` publish/
  unpublish via `requestAuthorized` a `/v1/agent-templates/`; marketplace
  análogo em `agent-marketplace-service.ts`. Sem sessão não há request
  (paridade documentada nas lanes marketplace_remote/account).
- Testes existentes cobrem gates com fake-token value-type e publish/update
  via wiring. Lacuna desta lane: (a) helper único de decisão signed-in com
  motivo (para log/coordenador); (b) round-trip pelas **3 rotas**
  (template-publish, install-template, install-marketplace, update) com
  fake account que faz **exchange real** `/v1/auth/access-token` (paridade
  `fetchBearer`) contra httptest; (c) flip signed_out→signed_in→signed_out
  com re-Attach no mesmo router; (d) signed-out não emite request algum.

## Arquivos criados

- `go/internal/teamapi/publish_signedin.go` (111 linhas) — helper de
  decisão/wiring: `PublishSignedInCapabilities()`,
  `PublishSignedInGate(account)`, `PublishSignedInDecision` e
  `NewPublishSignedInWiring(in) (MarketplaceAccountWiring, decision)`.
  Sem produtor próprio: delega a `NewMarketplaceAccountWiring`/
  `NewMarketplaceAccountDeps` (marketplace_account_deps.go) e nomeia a
  fronteira attach-time vs per-request.
- `go/internal/teamapi/publish_signedin_test.go` (472 linhas) — fakes:
  `publishSignedInFakeAccount` (MarketplaceRemoteTokenSource com exchange
  real `POST /v1/auth/access-token` via httptest, fallback session-token =
  paridade `account.fetchBearer`; estado mutável p/ flip) +
  `publishSignedInCentralAuth` (exchange + fake marketplace irmão
  `marketplaceRemoteFakeCentralAuth`). Tokens são fixtures canned;
  zero rede externa, zero userData real (t.TempDir via fixtures irmãs).

## O que foi provado (testes executados no PC)

Comandos (cwd `go/`):
`GOMAXPROCS=4 go build ./internal/teamapi ./internal/account` OK ·
`go vet` (ambas) OK · 5 testes novos PASS · irmãos
`-run 'TestMarketplace|TestAgentMarketplace'` PASS · `./internal/account`
PASS · `gofmt -l` limpo nos 2 arquivos.

1. `TestPublishSignedInDecisionMatrix` — nil / typed-nil / signed_out →
   gated (motivo `no signed-in account`); signed_in sem store →
   `signed in but incomplete wiring`; signed_in+store → RemoteOK + as 3
   caps. Decisão é local: 0 exchanges, 0 requests.
2. `TestPublishSignedInAttachAnnouncesAndServesRoutes` — signed_in:
   Attach anuncia `agent-publish-v1`/`agent-install-v1`/`agent-update-v1`,
   Gate abre, e as 4 rotas respondem 200 (template-publish,
   install-template, install-marketplace c/ receipt, update-marketplace).
   Exchange usou `Bearer <session-fixture>`; marketplace usou
   `Bearer <access-fixture>`; nenhum corpo de resposta vaza credencial.
3. `TestPublishSignedInSignedOutStaysGatedAndSilent` — signed_out: nada
   anunciado, Gate fechado, publish/install = 400 honesto (extras),
   update = 404 (rota só é attachada com updater), **zero** requests e
   **zero** exchanges ao CentralAuth fake.
4. `TestPublishSignedInFlipOnReattach` — boot signed_out → gated; sign-in
   + novo wiring + re-Attach no mesmo router → anuncia e publica;
   sign-out posterior (sem re-attach) → chamada falha honesta e **nenhuma**
   request sai (gate per-request de `client.bearer`).
5. `TestPublishSignedInUnauthorizedLeaksNoToken` — CentralAuth 401 →
   erro sem session/access fixture na mensagem.

## Anunciadas ou não?

**Anunciadas com conta signed-in + store + fonte + base URL** (condição já
fiada no daemon: `daemon/admin.go:325-343` passa o `*account.Client` real;
`main.go:168` só injeta conta `signed_in` no Load). Sem conta (ou sem
store/fonte), ficam gated: não anunciadas, rotas honestas, zero rede.
O dump de capabilities sem conta (250) seguir sem as 3 strings é o
comportamento correto — host signed-in anuncia +3. Promoção no inventário
exige dump verde sob condição signed-in (decisão do coordenador/gate).

## Linhas do coordenador (nenhuma obrigatória p/ anunciar)

O anúncio já funciona com a fiação atual (`admin.go:329-343`). Opcional,
para logar a decisão com motivo num lugar só — `go/internal/daemon/admin.go`:

Antes (linhas 329, 341):
```go
marketplaceWiring := teamapi.NewMarketplaceAccountWiring(teamapi.MarketplaceAccountDepsInput{...})
...
if attachedMarket := marketplaceWiring.Attach(d.router, svc); len(attachedMarket) > 0 {
```
Depois:
```go
marketplaceWiring, publishDecision := teamapi.NewPublishSignedInWiring(teamapi.MarketplaceAccountDepsInput{...})
d.logf("daemon: publish/install/update gate signed_in=%v remote_ok=%v (%s) caps=%v", publishDecision.SignedIn, publishDecision.RemoteOK, publishDecision.Reason, publishDecision.Capabilities)
...
if attachedMarket := marketplaceWiring.Attach(d.router, svc); len(attachedMarket) > 0 {
```
Sign-in após o boot (sem restart): não há produtor de evento de sign-in
neste host; ativação = repetir `NewPublishSignedInWiring` + `Attach` quando
a coordenação tiver esse sinal (provado pelo teste de flip). Não fabricar.

## Rascunho p/ docs/go-migration-prompt.md (Progresso)

> Lane `publish_signedin`: helper `NewPublishSignedInWiring`/decisão nomeada
> e 5 testes herméticos provando que `agent-publish-v1`,
> `agent-install-v1` e `agent-update-v1` anunciam e servem (4 rotas, com
> exchange real de access-token contra httptest e higiene de bearer)
> somente com conta signed-in + store/fonte/base URL — a fiação do daemon
> (`admin.go:325-343`, conta só injetada `signed_in` no Load) já produz
> isso no boot; signed-out fica gated com 400/404 honesto e zero rede, e
> o flip pós-boot funciona via re-Attach (sem produtor de evento de
> sign-in: restart é o caminho até ele existir). Sem mudança de contagem
> no dump sem conta (250 segue correto; signed-in soma +3).

## Riscos/divergências honestas

- Anúncio é attach-time: sign-out pós-boot não desanuncia (limitação
  documentada de `Attach`); a chamada falha fechada por request, sem rede.
  Pinado no teste 4 para não virar regressão silenciosa.
- O fake account modela `fetchBearer` (exchange+fallback) num teste
  `package teamapi` porque importar `internal/account` aqui seria ciclo
  (account importa teamapi). O cliente real está coberto pelos testes de
  `internal/account` (`marketplace_account_bearer_test.go`, PASS acima) e
  pelo assert de interface em `marketplace_account_bearer.go:57`.
- Skills/avatar remotos seguem seams opcionais nil no daemon (divergência
  já documentada em marketplace_remote_wiring.go); esta lane não muda isso.

## Marcos

- [x] relatório inicial (este)
- [x] leitura de código/fork concluída
- [x] helper + testes criados
- [x] gofmt/build/vet/test focado executado
- [x] relatório final
