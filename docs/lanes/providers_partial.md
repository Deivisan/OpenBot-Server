---
lane: providers_partial
status: done
model: muse-ember-1.1-free
session: ses_da3fab0b6ffeHZOWkmGVKu4oba
host: pc
updated: 2026-12-09T15:20:06-03:00
---

# Lane providers_partial — audit of 22 providers PARTIAL + 3 MCP PARTIAL

## Start (2026-12-09)

- Host: PC (`deivihome`, x86_64, 16 cores, 30 GiB) at the PC worktree
  `/home/deivi/Projetos/OpenBot-Server-worktrees/go`, branch `go`.
  Note: `/sys/class/thermal` exists on this PC too, so the brief's
  `test -d /sys/class/thermal -> phone` heuristic would misfire; the
  explicit brief host (PC) + 16 cores win. Compile/test locally allowed.
- Read: `AGENTS.md`, `docs/go-parity-inventory.md` §providers (30 modules:
  DONE 2 · PARTIAL 22 · MISSING 6) and §mcp (4 modules: DONE 1 · PARTIAL 3),
  `go/internal/teamapi/providers_gated.go`, `providers_tail_caps.go`,
  `mcp_admin.go`, `mcp_tail_caps.go`, `go/internal/daemon/daemon.go`
  wiring (lines 714-720) and `daemon/admin.go` (no provider/MCP matches).
  Skills loaded: `golang-how-to`, `golang-testing`, `golang-safety`.
- Scope: ONLY new files `go/internal/teamapi/providers_partial_*.go`.
  No edits to `providers_gated.go`, `mcp_admin.go`, `teamapi.go`,
  `daemon/*.go`, `go.mod`. No fabricated producer.

## Working hypothesis (to verify route by route)

- The 22 providers PARTIAL routes are registered by
  `WithProvidersGated` with `gatedRefusalHandler` (named Bun 400) and
  no producer seam (only `ModelSources` exists, for the already-DONE
  `provider-model-source-v1`). Under the opencode-only lock the Bun
  headless host passes no `admin.providers`/`providerAccounts` options,
  so Bun also gates+does not announce them.
- The 3 MCP PARTIAL already have a producer-gated attach:
  `WithMCPTailCapabilities` announces each only when its producer pair
  is wired (servers; servers+access; servers+sign-ins). The daemon
  wires it with empty deps today, so none of the 3 is announced.
- If verified, the honest deliverable is: a per-capability audit table
  (route + handler + producer + test) as data, plus
  `WithProvidersPartialCapabilities` that ensures the defs, announces
  ONLY capabilities whose producer is actually wired (none today for
  providers; MCP decided by the tail attach, here re-checked — never
  announced over a gated handler), and is idempotent. Everything else
  stays declared/gated.

## Audit (verified during the lane)

- Go: every route of the 25 PARTIAL rows is registered ONLY by
  `WithProvidersGated` (`gatedRefusalHandler`, named Bun 400) or, for
  MCP, by `WithMCPAdmin`/`WithMCPTailCapabilities` with empty deps in
  the daemon (`go/internal/daemon/daemon.go:714-720`). A route-by-route
  grep over `go/internal/` found no other registration and no producer
  seam for providers (only `ModelSources`, for the DONE
  `provider-model-source-v1`).
- Fork `@5221b9a`: headless `main.ts:1088` passes none of
  `admin.providers`, `providerAccounts`, `providerHostSignIns`,
  `providerUsageResets`, `providerSignOut`, `admin.defaultProvider`,
  `admin.providerEnvironment`, `admin.providerDetection`,
  `admin.claudeUserSetup`, `admin.claudeCompactWindow`, `mcpServers`,
  `mcpSignIns`, `mcpAccess`, `signInRelay`; `#servedCapabilities`
  (`src/main/team-api-server.ts:3595+`) gates each capability on its
  option (`:3619-3630`, `:3637-3642`, `:3661-3679`, `:3750-3760`,
  `:3792-3809`), so Bun headless announces NONE of the 25 and its
  routes answer the named 400 (`route-providers.ts:103`,
  `route-mcp.ts:53`).
- Ruling: **0 of 26 capability strings** (22 provider modules = 23
  strings, `provider-account-keys-v1` carries two; + 3 MCP) have
  route + real producer + test today. Announcing them now would
  advertise gated 400s and break Bun parity under the opencode-only
  lock. The MCP flip already exists and is owned by
  `WithMCPTailCapabilities` (producer-seam upsert); this lane must not
  create a second announce authority over gated handlers.

## Deliverable shape

- `providers_partial_caps.go`: the audit as data
  (`ProvidersPartialAudit`, defensive copies) + the gate attach
  `WithProvidersPartialCapabilities` (ensures defs idempotently,
  registers no routes, announces a row only when `Announce` is set in
  the same change that replaces its gated handlers AND every route is
  served — mirroring `Validate`). MCP rows stay `Announce=false`
  here forever (tail attach owns that flip).
- `providers_partial_caps_test.go`: completeness, gate-closed,
  gate-open-only-with-served-routes, idempotency, order independence,
  routes-stay-gated.

## Milestones

- [x] Start: env detected, AGENTS/inventory/existing code read.
- [x] Audit table (26 strings / 25 modules) verified against Go registrations + fork pin.
- [x] `providers_partial_caps.go` created.
- [x] `providers_partial_caps_test.go` created.
- [x] gofmt + build + vet + focused test executed on PC.
- [x] Final report + coordinator lines.

## Resultado final (2026-12-09, PC)

### Arquivos criados

- `go/internal/teamapi/providers_partial_caps.go` (529 linhas) —
  auditoria dos 26 strings PARTIAL como dado
  (`ProvidersPartialAudit`, cópias defensivas) + gate
  `WithProvidersPartialCapabilities`: garante os defs do manifesto
  (merge idempotente), anuncia SOMENTE linha com `Announce=true` e
  todas as rotas servidas com handler (mesma regra do `Validate`),
  registra ZERO rotas novas, retorna os nomes recém-anunciados.
- `go/internal/teamapi/providers_partial_caps_test.go` (300 linhas)
  — 6 testes herméticos (store fake, sem rede/userData real).
- Este relatório.

### Tabela por capability (resumo; completa no código)

| Capability | Rota(s) | Handler hoje | Produtor real | Teste | Anuncia? |
|---|---|---|---|---|---|
| 22 módulos providers (23 strings: `providers-v1`, custom-edit/harness/harness-choice, accounts, account-models, pool, pool-strategy, code, keys+api-keys, account-relay, host-sign-in, sign-out, usage-reset, provider-use, default, environment, detection, claude-compact-window, claude-user-setup, sign-in-relay, sign-in-relay-deep-link) — 71 refs POST | `providers_gated.go` (gated 400 nomeado Bun) | **nenhum** (sem `admin.providers`/`providerAccounts`/… sob o lock opencode; único seam providers é `ModelSources`, do DONE `provider-model-source-v1`) | `providers_gated_test.go` | **NÃO** |
| `mcp-access-v1` (2) | `gatedRefusalHandler` até `MCPTailDeps` wired | seam existe (`Servers+Access`), daemon passa vazio | `mcp_admin_test.go`+`mcp_tail_test.go` | **NÃO** (flip é do tail attach) |
| `mcp-sign-in-v1` (5), `mcp-sign-in-app-v1` (3) | idem | seam existe (`Servers+SignIns`), daemon passa vazio | idem | **NÃO** (idem) |

Evidência do fork `@5221b9a`: `main.ts:1088` não passa nenhuma das
opções gateadas; `#servedCapabilities` (`team-api-server.ts:3595+`,
grupos em `:3619-3630`, `:3637-3642`, `:3661-3679`, `:3750-3760`,
`:3792-3809`) anuncia nenhuma das 26; rotas Bun respondem 400
nomeado (`route-providers.ts:103`, `route-mcp.ts:53`). Anunciar
agora = anunciar 400 gated = produtor fabricado por anúncio +
divergência do Bun headless. **Anunciadas: 0.** As demais ficam
declaradas/gated, com condição de ativação por família registrada
na tabela: produtor real + troca dos handlers gated in-place +
teste hermético do produtor + flip de `Announce` no mesmo change
(o gate ainda recusa flip sem rotas servidas).

### Testes executados (PC, focados)

```sh
cd go
gofmt -w internal/teamapi/providers_partial_caps.go internal/teamapi/providers_partial_caps_test.go
GOMAXPROCS=4 go build ./internal/teamapi        # BUILD_OK
GOMAXPROCS=4 go vet ./internal/teamapi          # VET_OK
GOMAXPROCS=4 go test ./internal/teamapi/ -run 'TestProvidersPartial' -count=1 -v
# 6/6 PASS: AuditCompleteness, AuditDefensiveCopy,
# GateClosedOnFullWiring, GateOpensOnlyWithServedRoutes,
# IdempotentAndOrderIndependent, RoutesStayGated
GOMAXPROCS=4 go test ./internal/teamapi/ -run 'TestProvidersGated|TestProvidersTail|TestMCP|TestProvidersPartial' -count=1
# ok (vizinhos sem regressão)
```

Nota de ambiente: durante a lane, WIP de lanes paralelas quebrou o
build do pacote duas vezes (`agent_create_attach_test.go` import
não usado; depois `browser_view_caps.go`/`email_sync_attach.go`);
nas duas vezes os donos corrigiram sozinhos e o teste focado rodou
verde. Nenhum arquivo alheio foi tocado.

### Linhas do coordenador (daemon.go)

Após o bloco MCP tail, inserir (âncora atual: linhas 729-731):

```go
	// antes (daemon.go:729-731):
	if announced := d.router.WithMCPTailCapabilities(teamapi.MCPTailDeps{}); len(announced) > 0 {
		d.logf("daemon: mcp tail capabilities announced: %v", announced)
	}
	// depois: acrescentar logo após a linha 731
	if announced := d.router.WithProvidersPartialCapabilities(); len(announced) > 0 {
		d.logf("daemon: providers partial capabilities announced: %v", announced)
	}
```

Hoje retorna sempre vazio (nenhuma linha de log); o attach garante
os defs das 26 strings (merge no-op sobre os já garantidos por
`WithProvidersGated`/`WithMCPAdmin`) e vira o ponto único de flip
quando um produtor providers pousar. Ordem independente: pode ir
antes ou depois dos attaches gated.

### Rascunho para docs/go-migration-prompt.md (Progresso)

> Lane `providers_partial`: auditoria dos 22 providers PARTIAL
> (23 strings) + 3 MCP PARTIAL contra rota+handler+produtor+teste
> (fork `5221b9a` + grep de registros no Go). Resultado honesto:
> **0 anunciáveis** — todos os handlers são o gated 400 do Bun
> headless e nenhum produtor existe sob o lock opencode (`admin.
> providers`/`providerAccounts`/relay/sign-ins ausentes também no
> Bun). Entregue `providers_partial_caps.go`: tabela de auditoria
> como dado (`ProvidersPartialAudit`, 26 linhas com família Bun,
> rotas, handler, produtor, teste, condição de ativação) + gate
> `WithProvidersPartialCapabilities` (defs idempotentes, zero
> rotas novas, anuncia só `Announce=true` com todas as rotas
> servidas; MCP nunca anunciado aqui — flip continua do
> `WithMCPTailCapabilities`). 6 testes herméticos verdes
> (completude/cópia defensiva/gate fechado/gate só abre servido/
> idempotência+ordem/rotas seguem gated) + vizinhos sem regressão.
> Fiação pendente de 5 linhas no `daemon.go` (coordenador).

### Riscos / divergências honestas

- O gate confia no flag `Announce` da tabela: um flip futuro sem
  trocar os handlers gated anunciaria 400s. Mitigado por
  documentação de ativação no cabeçalho + teste que só abre o gate
  com rotas servidas; não há como provar "handler não é gated" por
  identidade de função em Go sem probe comportamental frágil —
  decisão registrada, não escondida.
- Tabela fixa de 81 refs pode desatualizar se `providers_gated.go`
  ganhar rotas; o teste de completude pina contagem e ordem, mas
  não compara contra o attach gated automaticamente. Se o
  coordenador preferir, um teste futuro pode cruzar as duas tabelas.
- MCP: se o daemon um dia wire `MCPTailDeps` reais, o tail attach
  anuncia e esta lane continua sem anunciar MCP por desenho
  (autoridade única) — comportamento correto, mas quem procurar o
  flip só aqui não o achará; a linha `Reason` de cada row MCP diz
  isso explicitamente.
