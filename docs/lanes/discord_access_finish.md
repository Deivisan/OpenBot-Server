---
lane: discord_access_finish
status: done
model: Muse Ember 1.1 Free (muse-ember-1.1-free)
session: ses_da40f54f8ffeFJSB3bx3YuztNL
host: pc
updated: 2026-12-09T17:58:24Z
---

# discord_access_finish — relatório da lane

## Arquivos criados
- `go/internal/connectors/discord_access_finish.go` — gate de enforcement
  fail-closed (`DiscordAccessGate.Evaluate/Allows`,
  `DiscordAccessService.DiscordAccessAllows`), `DiscordAccessAuthor`,
  sentinelas `ErrDiscordAccessDenied`/`ErrDiscordAccessNotWired`,
  `WrapDeliveryHandler` (decoration do handler de delivery, sem tocar o
  transport), `Registry.DiscordIngressHandlerWithAccess` +
  `Registry.AttachDiscordIngressWithAccess`, e
  `WithDiscordAccessCapability` (anexa as 3 rotas e reporta a capability
  pronta **só** com service+gate ligados).
- `go/internal/connectors/discord_access_finish_test.go` — testes
  herméticos (fakes, `t.TempDir()`, zero rede).
- Este relatório. Nenhum arquivo existente foi editado.

## Implementado vs. bloqueado
- **Implementado:** enforcement pronto para o ingress com paridade Bun
  (`#authorAllowed` messaging-service.ts:1718: lista vazia ⇒ todos;
  senão interseção de roles; `#receive`:1462 descarta mensagem negada).
  Gate lê só o store em memória via `DiscordAccessChecker`
  (`*DiscordAccessService.Access`): **zero relay/rede** (provado por
  contador do driver fake). Falha fechado em: gate nil/desabilitado
  (incl. typed-nil), ctx cancelado, guild em branco/desconhecida, erro
  de checker — divergência deliberada e documentada vs. `AuthorAllowed`
  (fail-open em nil, mantido intacto para compatibilidade).
  User id sozinho **nunca** autoriza (contrato não tem allow-list por
  usuário; autor com `ID` igual a role permitida e sem roles é negado).
  Interações/`removed` passam direto (Bun só filtra `#receive`;
  approval/stop mantêm o only-requester próprio). Log de negação:
  guild+reason, sem role/autor/texto.
- **Bloqueado (coordenador):** o flip de `Announced` no manifesto exige
  método em `*teamapi.Router` (arquivo teamapi, fora da lane; Go proíbe
  método em tipo não-local) + fiação no daemon. Sem isso a capability
  **não é anunciada** — honesto: rota+produtor+enforcement existem,
  falta só o attach do coordenador abaixo.

## Linhas do coordenador (exatas; daemon.go deriva com lanes paralelas — confira pelo snippet)

### 1) Novo arquivo `go/internal/teamapi/discord_access_cap.go` (criar)
Padrão `vault_connectors_caps.go`; refs do contrato discord-access-v1.ts:
```go
package teamapi

const DiscordAccessCapability = "discord-access-v1"

var discordAccessRouteRefs = []RouteRef{
	{Method: "POST", Path: "/v1/admin/connectors/discord/access"},
	{Method: "POST", Path: "/v1/admin/connectors/discord/roles"},
	{Method: "POST", Path: "/v1/admin/connectors/discord/access/update"},
}

// WithDiscordAccessCapability declares and announces
// discord-access-v1 when present. Idempotent.
func (r *Router) WithDiscordAccessCapability(present bool) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ensureCapabilityDefLocked(DiscordAccessCapability, discordAccessRouteRefs)
	if !present {
		return nil
	}
	r.setAnnouncedLocked(DiscordAccessCapability)
	return []string{DiscordAccessCapability}
}
```

### 2) `go/internal/daemon/daemon.go` — construir service+gate
Após `svc.Messaging.Logf = d.logf` (hoje ~L250; antes do bloco `ing := ingress.New`):
```go
		// Discord access (discord-access-v1): allow-list store in
		// userData + ingress gate. Built before the ingress attach
		// below so the gate wraps the Discord handler from the
		// first delivery; a corrupt store logs and leaves the
		// capability unannounced with the legacy plain attach.
		var discordAccessSvc *connectors.DiscordAccessService
		var discordAccessGate *connectors.DiscordAccessGate
		if accessSvc, accessErr := connectors.NewDiscordAccessServiceForRegistry(svc.Messaging, userData); accessErr != nil {
			d.logf("daemon: discord access unavailable: %v", accessErr)
		} else {
			discordAccessSvc = accessSvc
			discordAccessGate = connectors.NewDiscordAccessGate(accessSvc, d.logf)
		}
```

### 3) `go/internal/daemon/daemon.go` — trocar o attach (hoje ~L310)
```diff
-			svc.Messaging.AttachDiscordIngress(ing)
+			svc.Messaging.AttachDiscordIngressWithAccess(ing, discordAccessGate)
```
Gate nil/desabilitado cai para o attach simples atual (comportamento
legado), e o passo 4 não anuncia nesse estado.

### 4) `go/internal/daemon/daemon.go` — anexar rotas + anunciar (após `d.router.WithConnectors(connectors.Routes(svc))`, hoje ~L332)
```go
		// discord-access-v1: routes + announcement only when the
		// service and its ingress gate are both wired (the attach
		// refuses otherwise, and the Router flip follows its answer).
		if announced := connectors.WithDiscordAccessCapability(d.router, discordAccessSvc, discordAccessGate); len(announced) > 0 {
			if caps := d.router.WithDiscordAccessCapability(true); len(caps) > 0 {
				d.logf("daemon: discord access announced: %v", caps)
			}
		}
```
`routes.go` **não** precisa mudar (attach usa `AddRoutes`). Enforcement
**não** precisa tocar `deliverDiscordMessage`/`discord_transport.go`:
o wrapper roda antes de `HandleDiscordDelivery`. Depois da fiação:
rodar o gate completo + conferir `daemon_test.go` (asserções de caps
anunciadas) e o guard `check-capability-routes.py`.

## Testes executados (PC, focados)
```sh
cd go
gofmt -w internal/connectors/discord_access_finish.go internal/connectors/discord_access_finish_test.go
GOMAXPROCS=4 go build ./internal/connectors        # OK
GOMAXPROCS=4 go vet ./internal/connectors          # OK
GOMAXPROCS=4 go test ./internal/connectors -run 'TestDiscordAccessFinish' -count=1 -v
# PASS (8 testes): allow/deny por role, user-id≠role, guild em branco,
# store vazio=todos, guild desconhecida nega, erro de store nega,
# não-fiado nega (nil/typed-nil), ctx cancelado sem consultar checker,
# zero chamadas ao driver (sem rede), WrapDeliveryHandler
# (deny dropa, interaction/removed passam, unparsable passa),
# attach real no ingress (negada=0 turnos, permitida=1 turno),
# attach de capability exige service+gate (4 combos negados → 404).
GOMAXPROCS=4 go test ./internal/connectors -run 'TestDiscordAccess|TestDiscordDriverListRoles' -count=1  # ok
```
Honesto: `-race` nesses testes **falha por race pré-existente** do fake
`fakeThreadRunner` (telegram_threads_test.go, append sem lock vs leitura
do waitFor) — reproduz igual no teste antigo
`TestDiscordTransportMessageRunsTurnAndReplies`; fora do escopo da lane
(arquivo de outra lane). Durante a sessão, `go vet/build` também
quebrou transitoriamente por arquivo de lane paralela
(`internal/mcp/uiblock_transport.go`, campo/método `logf` duplicado);
a própria lane corrigiu e o ciclo acima passou limpo depois.

## Anunciada?
**Não** — por desenho até o coordenador aplicar os passos 1–4. O helper
`WithDiscordAccessCapability` recusa anexar qualquer coisa sem
service+gate, então não existe caminho para anunciar sem enforcement.

## Rascunho para `docs/go-migration-prompt.md` (Progresso)
> discord-access-v1 enforcement closed (lane discord_access_finish):
> ingress gate fail-closed over the stored allow-list (Bun
> `#authorAllowed` parity; empty list = everyone, shared role =
> allow, anything else/error = silent drop, zero relay calls),
> delivery-handler wrapper + `AttachDiscordIngressWithAccess`, and a
> capability attach that refuses to wire routes without service+gate.
> Hermetic tests green (build/vet/focused test on PC). Pending
> coordinator wiring: teamapi manifest flip + daemon construction/
> attach/announce (exact lines in docs/lanes/discord_access_finish.md);
> capability intentionally NOT announced until then.

## Riscos/divergências honestas
- Fail-closed ≠ Bun em erro de leitura: Bun lê SQLite síncrono (não
  falha); aqui erro de checker/guild desconhecida nega — só ocorre em
  miswiring ou guild fora do registry (ingress já dropa essas).
- Mensagem negada nem chega a `HandleDiscordDelivery`, logo não entra
  no registro das últimas 10 deliveries (ho/listagem de debug perde o
  rastro; o log do gate cobre guild+reason).
- Gate roda síncrono no caminho do handler (leitura em memória sob
  mutex do store, ≤50 roles) — não spawna goroutine; o spawn continua
  sendo do `DiscordIngressHandler` existente.
- Interações não são re-filtradas por role (paridade Bun): revogar a
  role no meio de um turno não cancela approval/stop já postados; o
  only-requester continua valendo.
- `WithDiscordAccessCapability` anexa via `AddRoutes` (append): chamar
  uma vez no startup, como os demais attaches do daemon.
