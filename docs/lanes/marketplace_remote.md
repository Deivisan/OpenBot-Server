---
lane: marketplace_remote
status: done
model: muse-ember-1.1-free
session: ses_da3e4520dffeVXITcIpKj21kP7
host: pc
updated: 2026-12-09T16:05:00-03:00
---

# Lane marketplace_remote — relatório

Objetivo: cliente CentralAuth/marketplace remoto (publish/install/update)
atrás dos seams `RemotePublish/RemoteUnpublish/RemoteInstallTemplate/
RemoteInstallMarketplace/RemoteUpdateMarketplace` de
`AgentMarketplaceDeps`, destravando `agent-publish-v1`, `agent-install-v1`
e `agent-update-v1` só com cliente + token reais. Arquivos novos com
prefixo `marketplace_remote_` em `go/internal/teamapi/`; sem editar
`agent_marketplace_*.go`, `account/*`, `daemon*.go`, `go.mod`.

## Início (2026-12-09)

- Host: brief manda PC (nproc=16, worktree do PC) → compila/testa focado
  com GOMAXPROCS=4 (`/sys/class/thermal` existe neste PC; vale o brief,
  como na lane agent_marketplace).
- Lido: AGENTS.md; `docs/lanes/agent_marketplace.md` (adapters gated +
  `AgentMarketplaceWiring`); contratos no fork @5221b9a
  (`agent-publish-v1.ts`, `agent-install-v1.ts`, `agent-update-v1.ts`,
  `ipc-agent-templates.ts`, `ipc-marketplace-agents.ts`,
  `agent-template-links.ts`); Bun `src/main/agent-template-service.ts`,
  `src/main/agent-marketplace-service.ts`,
  `central-auth-manager.ts` (`requestAuthorized`/`downloadAuthorized`/
  `resolveApiUrl`); servidor CentralAuth
  `apps/auth-api/.../v1/agent-templates/index.ts` (multipart 201) e
  `.../marketplace/agents/$agentId/install.ts` (`{receiptId}` →
  `{installed:true}`); Go `internal/teamapi/agent_marketplace_producers.go`,
  `internal/extras/{service,templates}.go`,
  `internal/account/{account,authorize}.go`,
  `internal/skills/marketplace.go`, `internal/routines/store.go`,
  `internal/daemon/admin.go`.
- Skills: golang-how-to, golang-security, golang-testing, golang-context.

## Achados (evidência)

- Publish (Bun): snapshot local (nome/título/descrição/seed/hue/skills/
  rotinas, `toAgentTemplateSnapshot` com trim) + avatar (arquivo) +
  card PNG 1200×630 em multipart `POST /v1/agent-templates/` (30s) →
  `OwnedTemplate{id,sourceAgentId,updatedAt}`; publication =
  `{templateId:id, shareUrl: <origem>/agents/<id>, publishedAt:updatedAt}`
  (origem: `agentTemplateShareOrigin` — loopback http preservado, senão
  `https://openbot.run`). Unpublish: `GET /v1/agent-templates/mine`
  (acha por `sourceAgentId`) → `DELETE /v1/agent-templates/{id}` →
  `{deleted:true}`. Segredos no snapshot são bloqueados antes do envio
  (`assertNoSecrets`).
- Install template (Bun): `GET /v1/agent-templates/{id}` (detail),
  exige `updatedAt == expectedUpdatedAt`, baixa avatar
  (`downloadAuthorized` + magic png/jpeg/webp), cria perfil, instala
  skills (marketplace `installVersion` / embedded via library),
  cria rotinas, avatar; rollback `deleteAgent`+withdraw em falha.
- Install marketplace/Update (Bun): `GET /v1/marketplace/agents/{id}/listing`,
  cria/atualiza perfil, skills `installVersion`, rotinas, avatar,
  `setMarketplaceSource`; recibo `POST .../{id}/install {receiptId}` →
  `{installed:true}` com erro engolido (só fresh install).
- `requestAuthorized` (Bun): sem session token → 401
  "sign in required" sem rede; Bearer = access token (retry com o
  session token em 401 de access token expirado). No Go,
  `account.Client.fetchBearer` já faz o exchange com fallback pro
  session token, mas **não é exportado** (só `State/APIURL/MachineToken`
  etc.) → esta lane define a interface `MarketplaceRemoteTokenSource`
  (`BearerToken/APIURL/State`) e as **linhas do coordenador** adicionam
  `BearerToken(ctx)` ao `account` (1 método, sem editar nesta lane).
- Go hoje: adapters gated validam shape e delegam (erros remotos →
  409). `extras.AgentSource` no daemon devolve só id+name (snapshot de
  publish incompleto até as linhas do coordenador). `skills.Marketplace`
  não instala skill version remota ("no marketplace catalog on this
  host") → seam opcional injetável; sem seam, perfil é criado sem
  skills (divergência documentada, precedente da lane de import).
  Rotinas têm produtor real (`routines.Store.SaveRoutine`). Perfil
  tem update real (`SQLStore.AgentAdminFinalSetProfile`, mesmo pacote).

## Desenho

- `marketplace_remote_client.go`: cliente HTTP injetável (base URL +
  token source + `*http.Client`), timeouts 15s/30s (publish e download,
  paridade Bun), erros sentinela signed-out/unauthorized/not-found
  (status + corpo truncado a 200 runes, **token nunca em erro/log**),
  métodos publish (multipart)/owned/unpublish/getTemplate/
  getListing/recordInstall/downloadAuthorized + shareUrl Bun-parity.
- `marketplace_remote_wiring.go`: `MarketplaceRemoteDeps` →
  `RemoteFuncs()` devolve `AgentMarketplaceDeps` com os 5 funcs só com
  cliente habilitado (`State()=="signed_in"`) + store + AgentSource;
  publish com snapshot validado + scan de segredos (subconjunto dos
  detectores Bun em `packages/logging`), install com download/checks/
  criação via factory da lane anterior + rollback, update via listing +
  `AgentAdminFinalSetProfile`.
- Testes herméticos com `httptest` fake CentralAuth + SQLite fixture
  existente (`sqlStoreFixture`/`agentMarketplaceFixture`).

## Entrega (2026-12-09)

Arquivos criados:

- `go/internal/teamapi/marketplace_remote_client.go` (846 linhas):
  `MarketplaceRemoteClient` injetável (base URL + 
  `MarketplaceRemoteTokenSource` + `*http.Client`), Bearer por chamada
  via token source, timeouts 15s (JSON) / 30s (publish multipart e
  download, paridade Bun), sentinelas
  `ErrMarketplaceRemoteSignedOut/Unauthorized/NotFound` (401/403→
  unauthorized, 404→not-found; corpo truncado a 200 runes; **token
  nunca em erro ou log**, provado em teste), métodos
  `PublishTemplate` (multipart snapshot/sourceAgentId/avatar/card →
  publication com shareUrl Bun-parity), `ListOwnedTemplates`,
  `UnpublishTemplate` (`{deleted:true}`), `GetTemplateDetail`,
  `GetMarketplaceListing`, `RecordInstall` (`{installed:true}`),
  `DownloadAuthorized` (relativo resolve na base; cap 16 MiB),
  `TemplateShareURL` (origem loopback preservada, senão
  `https://openbot.run`; id de 22 chars exigido). Decoders validam
  bounds INPUT_LIMITS/AGENT_TEMPLATE_LIMITS do fork (nome 80, título
  120, descrição 2000, skills 32/embedded 10, rotinas 128, snapshot
  ≤1 MB, hue na paleta, seed pattern).
- `go/internal/teamapi/marketplace_remote_wiring.go` (662 linhas):
  `MarketplaceRemoteDeps{Account, BaseURL, HTTPClient, Local,
  AgentSource, Skills?, Routines?, Avatar?}` → `RemoteFuncs()`
  (ok só com cliente construível + `State()=="signed_in"` + Store +
  AgentSource) e `MergeRemoteFuncs(&deps)`. Publish: snapshot via
  `extras.PreviewTemplate` + checks Bun (`agentTemplateSnapshotProblem`:
  instruções vazias, seed/hue, skills>32/embedded>10, >1 MB) + scan de
  segredos (subconjunto RE2 dos detectores de `packages/logging`:
  Bearer, auth header, credential assignment, prefixes conhecidos
  com boundary manual, JWT, PEM, webhook, cookie, query, URL password
  — sem o machinery de saved-values, mas recusando igual) + card PNG
  1200×630 (`isAgentTemplateCardPng`). Install template: detail →
  `updatedAt==expectedUpdatedAt` → avatar download+sniff → perfil via
  factory da lane anterior → skills (seam) → rotinas (`routines.Store`
  real, schedule interval re-carimbado) → avatar (seam), rollback
  total em falha. Install marketplace: idem + recibo
  `POST .../install {receiptId}` com erro engolido (paridade Bun).
  Update: listing → agente existe → skills/rotinas → 
  `AgentAdminFinalSetProfile` → avatar; retorna o nome do listing.
- `go/internal/teamapi/marketplace_remote_test.go` (790 linhas):
  11 testes herméticos (fake CentralAuth httptest + SQLite fixture):
  publish ponta-a-ponta (multipart/trim/avatar/card/Bearer/shareUrl
  loopback), publish bloqueia segredo (servidor nunca chamado, erro
  sem eco) e card inválido, gating signed-out (nil/sem token) e por
  pré-requisitos, 401/404 sentinelas + higiene de token, detail
  inválido/id inválido sem rede, install template (perfil+skills+
  avatar+rotinas reais no store, stale recusa sem criar), install
  marketplace (recibo 500 engolido, body conferido), unpublish
  (delete+no-op), update (renomeia no store, ausente→erro), wiring
  anuncia as 3 caps + rotas respondem end-to-end, signed-out não
  anuncia, shareUrl canônico.

Implementado vs bloqueado:

- ✅ Cliente CentralAuth completo (acima) — publish/unpublish/
  getTemplate/getListing/recordInstall/download com shapes do fork.
- ✅ As 3 caps anunciam **só** via `RemoteFuncs` ok (cliente +
  signed-in + store + source), pelos gates existentes. Sem
  marketplace/token fabricado: sem conta, `RemoteFuncs` devolve zero
  e o wiring injeta nada (400 honesto das rotas).
- 🔒 Fiação em produção depende das linhas do coordenador abaixo
  (`BearerToken` no account não existe ainda — `fetchBearer` é
  privado; `internal/account` importa `teamapi`, então nem o teste
  pode importar account de volta: o fake usa sentinel local).
- ⚠️ Divergências de apply (documentadas no código): sem seam de
  skills (`internal/skills` não instala version remota) o agente
  instalado nasce sem skills; sem seam de avatar, bytes são
  baixados/validados mas não aplicados; título/hue do perfil seguem
  o resumo atual da factory (lane agent_create); rotinas de update
  só adicionam (sem reconciliação modified/owned do Bun);
  `marketplaceSource` não é persistido. Publish depende do
  `AgentSource` completo (linhas abaixo): hoje o daemon só devolve
  id+name, e o publish recusa honestamente (sem instruções) até lá.

## Linhas do coordenador

1) `go/internal/account/account.go` — após `fetchBearer`
(linhas 405–418 hoje; âncora: o fim de `fetchBearer` antes do
comentário de `MachineToken`):

antes:
```go
	return token
}

// MachineToken returns the stored machine token for this host, or
```

depois:
```go
	return token
}

// BearerToken returns the account access bearer (fetchBearer:
// access-token exchange with session-token fallback).
// ErrSignedOut when no session token is loaded. The returned value
// is a credential: never log it or put it in an error.
func (c *Client) BearerToken(ctx context.Context) (string, error) {
	c.mu.Lock()
	signedOut := c.sessionToken == ""
	c.mu.Unlock()
	if signedOut {
		return "", ErrSignedOut
	}
	return c.fetchBearer(ctx), nil
}

// MachineToken returns the stored machine token for this host, or
```

Com isso `*account.Client` satisfaz
`teamapi.MarketplaceRemoteTokenSource` (BearerToken/APIURL/State).

2) `go/internal/daemon/admin.go` — bloco do marketplace
(linhas 317–326 hoje):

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
```

depois:
```go
	marketplaceDeps := teamapi.AgentMarketplaceDeps{
		Store:           d.sqlStore,
		TailStore:       d.sqlStore,
		Channels:        d.channelStore,
		AgentsRoot:      filepath.Join(d.userData, "agents"),
		HermesLinksPath: filepath.Join(d.userData, "openbot-hermes-imports-v1.json"),
		ImportSpoolDir:  filepath.Join(d.userData, "agent-import-v2-spool"),
	}
	// Marketplace remoto (CentralAuth): só liga com conta signed-in
	// carregada; signed-out mantém publish/install/update gated.
	if acct, ok := d.cfg.Account.(*account.Client); ok && acct != nil {
		teamapi.MarketplaceRemoteDeps{
			Account:     acct,
			Local:       marketplaceDeps,
			AgentSource: svc.AgentSource,
			Routines:    d.routines,
		}.MergeRemoteFuncs(&marketplaceDeps)
	}
	marketplaceWiring := teamapi.NewAgentMarketplaceWiring(marketplaceDeps)
```

Efeito esperado: com conta signed-in no boot, o log ganha
`agent marketplace attached: [... agent-publish-v1 agent-install-v1
agent-update-v1]`; signed-out, nada muda. `d.routines` é
`*routines.Store` (daemon.go:449). Seams Skills/Avatar ficam nil
(até existirem instalador de skill version remota e setter de
avatar) — divergência documentada acima.

3) `go/internal/daemon/admin.go` — `svc.AgentSource`
(linhas 51–64 hoje, devolve só id+name): completar o parse para o
publish ter snapshot real. Trocar o corpo por:

```go
	svc.AgentSource = func(agentID string) (extras.TemplateAgent, bool) {
		raw, found, err := d.sqlStore.Agent(context.Background(), agentID)
		if err != nil || !found {
			return extras.TemplateAgent{}, false
		}
		var parsed struct {
			ID          string `json:"id"`
			Name        string `json:"name"`
			Title       string `json:"title"`
			Description string `json:"description"`
			AvatarSeed  string `json:"avatarSeed"`
			AvatarHue   *int64 `json:"avatarHue"`
		}
		if err := json.Unmarshal(raw, &parsed); err != nil || parsed.ID == "" {
			return extras.TemplateAgent{}, false
		}
		var hue *int
		if parsed.AvatarHue != nil {
			v := int(*parsed.AvatarHue)
			hue = &v
		}
		return extras.TemplateAgent{
			ID: parsed.ID, Name: parsed.Name, Title: parsed.Title,
			Description: parsed.Description, AvatarSeed: parsed.AvatarSeed,
			AvatarHue: hue,
		}, true
	}
```

(skills/rotinas/avatarImage do snapshot seguem vazios neste source
— completá-los exige listing de skills/rotinas do agente no daemon,
fora desta lane.)

## Testes executados (PC, 2026-12-09)

```
gofmt -w marketplace_remote_client.go marketplace_remote_wiring.go marketplace_remote_test.go  # ok
GOMAXPROCS=4 go build ./internal/teamapi ./internal/account   # ok (BUILD_OK)
GOMAXPROCS=4 go vet ./internal/teamapi ./internal/account    # VET_OK*
GOMAXPROCS=4 go test ./internal/teamapi -run TestMarketplaceRemote -count=1 -v
# PASS 11/11 (0.072s)
GOMAXPROCS=4 go test ./internal/teamapi -run 'TestAgentMarketplace|TestAgentTail|TestAnnounceAudit|TestAgentExt|TestAgentCreate' -count=1  # ok
GOMAXPROCS=4 go test ./internal/account -count=1  # ok
GOMAXPROCS=4 go test ./internal/extras -count=1   # ok
```

\* `vet`/testes da package esbarram no arquivo **untracked de outra
lane** `agent_events_final_snapshot_test.go` (fake sem
`RespondToApproval`): rodei vet+testes com esse arquivo temporariamente
movido para fora da package e restaurado byte-idêntico em seguida
(sha256 conferido: `066a07aa…`). Sem a janela, o erro é só dele:
`agent_events_final_snapshot_test.go:67:12: ... does not implement
PendingInputSource (missing method RespondToApproval)`. Nada do meu
código foi alterado por isso. Build não-teste passa sem janela.

## Rascunho para docs/go-migration-prompt.md (Progresso)

> Lane `marketplace_remote` (2026-12-09): cliente CentralAuth/
> marketplace em `go/internal/teamapi/marketplace_remote_client.go`
> (Bearer via token source injetável, multipart publish, detail/
> listing/recibo/download, sentinelas signed-out/unauthorized/404,
> shareUrl Bun-parity, token nunca em erro) e
> `marketplace_remote_wiring.go` ligando os 5 `Remote*` funcs:
> publish com snapshot validado + scan de segredos, install
> template/marketplace com avatar validado, rotinas reais e rollback,
> update via `AgentAdminFinalSetProfile`. `agent-publish-v1`,
> `agent-install-v1` e `agent-update-v1` anunciam **só** com cliente
> + conta signed-in (gate `RemoteFuncs`), via 3 blocos do coordenador
> (export `BearerToken` no account, merge no daemon, AgentSource
> completo). Divergências: skills de marketplace e avatar dependem
> de seams inexistentes no host (sem eles o perfil instala sem o
> payload), `marketplaceSource` não persistido, scan de segredos é
> subconjunto RE2 dos detectores Bun. 11 testes herméticos verdes
> (httptest fake), sem regressão focada.

## Riscos / divergências honestas

- Anúncio: com as linhas do coordenador, sem conta signed-in no boot
  nada anuncia (correto); com conta, anuncia mesmo com seams
  Skills/Avatar nil — agente instalado sem skills/avatar de payload
  (precedente da lane de import; decisão do orquestrador ao aplicar
  ou não o bloco 2).
- Publish sem o bloco 3 recusa com "no instructions" (source atual
  só id+name) — honesto, mas a cap anunciada antes do bloco 3
  falharia em todo publish; aplicar 2+3 juntos.
- Scan de segredos: subconjunto — formas fora dos detectores Bun
  (valores salvos registrados em runtime, padrões exóticos) podem
  passar; o servidor CentralAuth valida o snapshot no POST, mas não
  roda o `assertNoSecrets` do host Bun.
- Decode de listing não revalida `creatorName`/contagens (campos não
  lidos pelo apply); schedule de rotina fica raw e quem rejeita é o
  routines store no save.
- `BearerToken` do coordenador usa o `fetchBearer` atual (sem cache/
  retry em 401 como o Bun `AccountAccessTokens`): token de acesso
  expirado no meio cai para o session token pelo fallback existente.
