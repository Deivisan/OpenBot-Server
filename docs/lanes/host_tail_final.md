---
lane: host_tail_final
status: done
model: muse-ember-1.1-free
session: ses_da3e18e03ffdrXXNgtyKHj6zOr
host: pc
updated: 2026-12-09T15:46:29-03:00
---

# host_tail_final — início

Objetivo: decidir escopo e entregar defs/attach honestos (se couber) para
`hosted-site-event-markers`, `near-payment-v1` e `remote-desktop` (MISSING
no dump), com base no fork @ `5221b9a`: Bun headless não injeta
`hostedSites`/`nearWallet`/`remoteScreen`. Sem fabricar site/wallet/desktop,
sem anunciar sem produtor.

Ambiente: PC (`nproc=16`; thermal presente no host, mas brief manda PC),
worktree `/home/deivi/Projetos/OpenBot-Server-worktrees/go`, branch `go`.
Arquivos novos apenas em `go/internal/teamapi/` com prefixo
`host_tail_final_`; proibido editar `host_*.go`, `routines_markers*.go`,
`hosted_sites*.go`, `daemon*.go`, `go.mod`.

## Marco: início
- Skills carregadas: golang-how-to (orquestrador), golang-testing, golang-safety.
- Lendo: inventário §admin/host (§6 lines 269-296), §remote-screen (492-496),
  §misc (498-550, linhas near-* 520-521), §7 Electron-only (566 remote-desktop),
  §9 baseline remote desktop (619), §10 item 10 (644 cita os três).
- Próximo: relatórios `hosted_sites.md`/`routines_markers.md`, Go existente e
  contratos/produtor no fork.

## Marco: decisão (fork @5221b9a222 conferido)

- Bun headless (`packages/server-headless/src/main.ts:1088` TeamApiServer)
  **não passa** `hostedSites`, `nearWallet` nem `remoteScreen`
  (grep vazio nas opções). Switch `#servedCapabilities`
  (`team-api-server.ts:3610-3611,3659,3690`): `remote-desktop-setup`
  exige `remoteScreen.checkSetup+test`; `near-wallet-v1` exige
  `nearWallet`; `hosted-sites-v1` exige `hostedSites` — todos gated-off
  no headless. `hosted-site-event-markers`, `near-payment-v1` e
  `remote-desktop` não têm case no switch (fallthrough anuncia no Bun),
  mas os produtores são desktop: HostedSiteCoordinator
  (`hosted-site-coordinator.ts`), wallet carimbando `nearPayment`
  (`near-wallet-service.ts` + projeção `near-payment-v1.ts`), e o
  gateway Sunshine/Moonlight (`remote-screen-gateway.ts`,
  `route-remote-screen.ts` 503 `host_unavailable` sem `remoteScreen`).
- Decisão:
  | Superfície | Escopo | Entrega nesta lane |
  |---|---|---|
  | `hosted-site-event-markers` | in-scope **gated/def-only** (server-mode; sem produtor de publish) | def declarado, nunca anunciado; builders/gate já em `routines_markers.go` |
  | `near-payment-v1` | in-scope **gated/def-only** (projeção pura; sem wallet) | def declarado, nunca anunciado; projeção já em `routines_markers.go` |
  | `remote-desktop` (+ irmão `remote-desktop-setup`) | **out-of-scope / ELECTRON-ONLY excluded** (inventário §7/§9: facility Sunshine vendored do desktop) | rotas HTTP `/v1/remote-screen/*` honestas 503 espelhando Bun sem `remoteScreen`; nunca anunciado; upgrade `/v1/remote-desktop` segue fora do Router |
- Go existente: `baseline_caps_ext.go` já declara os defs deferred
  (remote-desktop linha 319-321, setup 330-333, hosted marker 323) e o
  daemon chama `WithBaselineCapsExt`+`WithRoutineMarkerCapabilities`
  (`daemon.go:860-865`), mas **não** chama `WithHostedSitesCapabilities`
  e não há nenhuma rota `/v1/remote-screen/*` (404 hoje). Esta lane só
  adiciona arquivo novo: attach idempotente que mescla os defs e registra
  as rotas gated 503; anuncia **zero**.
- Próximo: escrever `host_tail_final_caps.go` + teste.

## Marco: arquivos criados

- `go/internal/teamapi/host_tail_final_caps.go` — tabela de decisão no
  cabeçalho + `HostTailFinalDecisions()` (4 linhas), constantes de rota,
  handlers gated 503 `host_unavailable` (textos exatos i18n en do Bun,
  gate antes do parse do body, 426 `protocol_mismatch` p/ protocol<4 em
  setup/test) e `WithHostTailFinalCapabilities()` (idempotente, anuncia
  zero; defs mesclam via `ensureCapabilityDefLocked`).
- `go/internal/teamapi/host_tail_final_caps_test.go` — 5 testes
  herméticos (decisões, defs nunca anunciados + idempotência, 503 gated
  com body malformado, gate 426, merge com baseline+markers).

## Linhas do coordenador (exatas, estado atual)

`go/internal/daemon/daemon.go`, após a linha 865
(`d.router.WithRoutineMarkerCapabilities()`), inserir:

```go
	// Host tail (lane host_tail_final): remote-screen gated 503s
	// (ELECTRON-ONLY) + defs dos markers hosted-site/near-payment;
	// anuncia nenhum.
	if announced := d.router.WithHostTailFinalCapabilities(); len(announced) > 0 {
		d.logf("daemon: host tail capabilities announced: %v", announced)
	}
```

Nenhuma outra fiação é necessária nesta lane: os defs já existem via
`WithBaselineCapsExt` (daemon.go:860) e `WithRoutineMarkerCapabilities`
(daemon.go:865) — o merge é idempotente em qualquer ordem. Ativação
futura (não aplicar agora): `hosted-site-event-markers` depende da
fiação de `WithHostedSitesCapabilities` listada em
`docs/lanes/hosted_sites.md` (hoje o daemon **não** chama esse attach —
conferido por grep); `near-payment-v1` depende de um serviço de wallet
que carimbe `nearPayment`. Nenhum dos dois vira anúncio por esta linha.

## Testes executados (PC, focado)

```sh
cd go
gofmt -w internal/teamapi/host_tail_final_caps.go internal/teamapi/host_tail_final_caps_test.go
GOMAXPROCS=4 go build ./internal/teamapi   # OK
GOMAXPROCS=4 go vet ./internal/teamapi     # OK
GOMAXPROCS=4 go test ./internal/teamapi -run 'TestHostTailFinal' -count=1 -v
# PASS — TestHostTailFinalDecisions, TestHostTailFinalAttachDeclaresNeverAnnounces,
# TestHostTailFinalRemoteScreenGated503 (8 subcasos), TestHostTailFinalSetupProtocolGate,
# TestHostTailFinalDefsMergeWithBaselineAndMarkers
# ok github.com/Deivisan/OpenBot-Server/go/internal/teamapi 0.036s
```

Sem `go test ./...`, sem commit/push, sem tocar `go.mod`/`bun/`/`rust/`.

## Rascunho para docs/go-migration-prompt.md (Progresso)

> Lane `host_tail_final`: fecha a decisão da cauda host (3 MISSING do
> dump). `hosted-site-event-markers` e `near-payment-v1` ficam
> **in-scope gated/def-only**: marcadores/projeção puros já existem
> (`routines_markers.go`), mas os produtores são desktop
> (HostedSiteCoordinator / near-wallet carimbando pagamentos) e o Bun
> headless não injeta `hostedSites`/`nearWallet` — declarados, nunca
> anunciados. `remote-desktop` (+`remote-desktop-setup`) fica
> **out-of-scope ELECTRON-ONLY** (Sunshine/Moonlight vendored; Bun
> headless nunca passa `remoteScreen`): novo attach
> `WithHostTailFinalCapabilities` registra as 6 rotas HTTP
> `/v1/remote-screen/*` como 503 `host_unavailable` honestos (textos e
> ordem do Bun sem produtor, 426 p/ protocol<4 em setup/test), sem
> anunciar nada e sem fabricar desktop/wallet/site. Fiação: 3 linhas
> no daemon após `WithRoutineMarkerCapabilities` (daemon.go:865).

## Riscos/divergências honestos

- As três superfícies **seguem fora do dump de anunciadas** de
  propósito: esta lane resolve a decisão e o gated honesto, não o
  anúncio. Quem medir o dump continuará vendo MISSING até o
  coordenador classificar remote-desktop como excluded e
  markers/near-payment como gated/def-only no inventário.
- Divergência deliberada vs fallthrough do Bun: no fork,
  `hosted-site-event-markers`/`near-payment-v1`/`remote-desktop` não
  têm case no switch e anunciariam no headless mesmo sem produtor
  (o encoder desktop filtra/projeta). Aqui não anunciamos sem
  produtor (regra da lane) — se o orquestrador preferir paridade
  literal com o fallthrough, é um flip de uma linha por superfície
  nos attaches existentes, não trabalho novo.
- O ref `GET /v1/remote-desktop` (upgrade WebSocket) segue só como
  ref de manifesto, sem handler HTTP: registrá-lo no Router
  responderia 503 a um upgrade que pertence ao gateway/bridge.
- O gate 426 usa `req.Peer.Protocol` (0 = socket local → 503); no
  bridge o protocolo negociado é 9/10, então o 426 é só paridade de
  contrato em teste, sem efeito prático hoje.
