---
lane: acp_registry
status: done
model: Muse Ember 1.1 Free (muse-ember-1.1-free)
session: unknown
host: pc
updated: 2026-12-09T18:04:36Z
---

# Lane acp_registry — acp-registry-v1 (6 rotas)

- Início: leitura de AGENTS.md, inventário §misc (acp-registry-v1 MISSING, gated-off no Bun headless), contrato do fork @5221b9a, Bun route/catalog/install, Go existente.
- Host: PC (16 cores; brief manda compilar/testar focado). Branch `go`.
- Objetivo: novos arquivos `acp_registry_` em `go/internal/teamapi/` e/ou `go/internal/acp/`; search/installed/status sobre catálogo injetável, install atrás de seam; `WithACPRegistryCapabilities` anuncia só com catálogo+installer ligados.
- Marco: relatório criado antes de codar.
- Leitura completa: contrato (6 rotas POST, shapes), Bun route (400 gated antes de requireAdmin; erros de parse/operação → 409), `acp-registry.ts` (records `installed.json`, status/installing/failed, cancel, rollback, uninstall com `removed`), catalog (URL CDN, 8 MiB, https, dedupe, skip-inválidos), install (binary sha256/extract, npx via npm, uvx via uv, check ACP), boundary (regex ids), headless NÃO passa `acpRegistry` (gated-off, `team-api-server.ts:3692`).
- Desenho: `internal/acp/acp_registry_catalog.go` (tipos, parse, HTTPCatalog, target, filtro), `internal/acp/acp_registry_prepare.go` (seam + installer real binary/npm/uv com runner/check injetáveis), `internal/teamapi/acp_registry.go` (serviço, store de records, rotas, `WithACPRegistryCapabilities`), testes herméticos nos dois pacotes. Custom-agents persistence/runtime = seam (Bun `CustomAgentChanges`); sem produtor no host hoje → gated refusal honesto quando não ligado.

## Entrega (2026-12-09T18:04Z)

Arquivos criados:

- `go/internal/acp/acp_registry_catalog.go` — tipos do catálogo ACP, `ParseRegistryCatalog` (envelope ≤1000, skip inválidos/duplicados como o Bun), `HTTPCatalog` (https final sem userinfo, 8 MiB, ctx), `RegistryTarget`/`DistributionsFor`/`FilterRegistryAgents`.
- `go/internal/acp/acp_registry_prepare.go` — seam `RegistryInstaller` + `RealRegistryInstaller`: binary (download https ≤512 MiB, sha256, extract zip/tar.gz anti-traversal/não-regular, raw copy, chmod), npx (npm via `PackageRunner`, bin do package.json), uvx (uv tool install, pin `@→==`), validação final dentro do payload; hook `Check` opcional (probe ACP do Bun não portado — divergência declarada no código).
- `go/internal/teamapi/acp_registry.go` — serviço espelhando `acp-registry.ts` (records `installed.json` 0700/0600 atômico, status installing/failed, cancel por registryId, commit serializado + rollback, uninstall com removed+rm da generation atrás de `WithRuntimeRemoval`), 6 rotas POST Admin, parsers do boundary, erros 409 `registry_error` com textos EN do Bun (parse incluso, como a rota Bun), scrub de secrets de env do catálogo, e `WithACPRegistryCapabilities`.
- `go/internal/acp/acp_registry_catalog_test.go` — 13 testes (parse, target, filtro, HTTP via TLS httptest, zip/tar/checksum/traversal, npx/uvx com runner fake, prerequisite, relative path).
- `go/internal/teamapi/acp_registry_test.go` — 10 testes (gated 400 sem fiação, search/installed/status, install happy path com record persistido, tabela de falhas 409, status failed, catálogo fora do ar, busy+cancel, remove, gate admin 403, anúncio só ligado).

Bloqueado/adiado (honesto, sem produtor fabricado):

- **Não anunciada por padrão**: `WithACPRegistryCapabilities` só anuncia `acp-registry-v1` com Dir+Catalog+Installer+Agents ligados. Hoje o host Go não tem store de custom agents (`custom-agents-v1` segue refusal gated em `misc_admin_caps.go`) nem gate de runtime removal — a seam `ACPRegistryCustomAgents` fica para o daemon implementar; sem ela as rotas respondem o 400 `registryUnavailable` do Bun headless e a capability não é anunciada. Paridade com o Bun headless (que também não passa `admin.acpRegistry`, `team-api-server.ts:3692`).
- Probe `checkAcpAgent` do fim do prepare Bun: exposto como hook `Check` opcional no installer; `acp.Client` atual spawna `<cmd> acp` (forma subcomando) e não serve de probe genérico. Sem hook, nenhuma sondagem roda — registrado como divergência, nunca como passe fabricado.
- `redactText` completo do logging Bun: a lane faz scrub dos valores de env do catálogo (≥4) nas mensagens de erro de install; padrões gerais de segredo do logger não foram portados.

Testes executados (PC, focados):

- `GOMAXPROCS=4 go build ./internal/acp` — ok. `go build ./internal/teamapi` — ok no início; no fim da sessão o build da package passou a falhar por arquivo de outra lane em edição (`workflow_producers_github.go:743`, `regexp.QuoteMeta(bot any)`), alheio a esta lane.
- `go vet ./internal/acp` — ok. `go vet ./internal/teamapi` — bloqueado pelos mesmos arquivos alheios (`itoa` duplicado `crm_email_test.go:309` × `workflow_producers_portable.go:172`; `email_imap_test.go` quebrado).
- `go test ./internal/acp -run ACPRegistry -count=1 -v` — **13/13 PASS**.
- `go test ./internal/teamapi -run ACPRegistry -count=1 -v` — **10/10 PASS** sob `-overlay` que substitui apenas os 3 arquivos de teste quebrados de outras lanes (e uma cópia corrigida de `workflow_producers_github.go` em /tmp; nenhum arquivo do worktree foi tocado). Sem overlay, o binário de teste da package nem compila hoje por essas colisões externas.

Linhas do coordenador (nenhuma em `teamapi.go`; o manifest é criado por `ensureCapabilityDefLocked`):

1. `go/internal/daemon/admin.go`, após a linha `d.logf("daemon: misc admin attached: %v", attachedMiscAdmin)` (~298):

```go
attachedACPRegistry := d.router.WithACPRegistryCapabilities(teamapi.ACPRegistryDeps{
	Dir: d.userData,
	// Catalog: &acp.HTTPCatalog{},                      // produtor real, ligar com o item 2
	// Installer: &acp.RealRegistryInstaller{Check: /* probe ACP */},
	// Agents: /* adaptador CustomAgentChanges do daemon */,
	// WithRuntimeRemoval: /* gate de remoção do runtime */,
})
d.logf("daemon: acp registry attached: %v", attachedACPRegistry)
```

Sem Catalog/Installer/Agents as 6 rotas registram o refusal 400 gated (paridade Bun headless) e nada é anunciado. Ao ligar os três produtores + store de custom agents, o mesmo attach anuncia `acp-registry-v1` sem mudar as rotas. `go/internal/daemon/admin.go` já importa `internal/acp` (pending inputs); conferir import ao descomentar.

Rascunho para `docs/go-migration-prompt.md` (Progresso):

> Lane `acp_registry`: `acp-registry-v1` implementada em arquivos novos (`internal/acp/acp_registry_{catalog,prepare}.go`, `internal/teamapi/acp_registry.go`) — catálogo CDN com parse/skip do Bun, installer real binary/npm/uv atrás de seams, serviço install/cancel/remove com records+rollback, 6 rotas Admin e attach `WithACPRegistryCapabilities`. Não anunciada por padrão: falta a store de custom agents no host (seam `ACPRegistryCustomAgents`); sem fiação completa responde o 400 gated do Bun headless. 23 testes herméticos verdes (acp direto; teamapi sob overlay por quebra transitória de outras lanes no worktree compartilhado).

Riscos/divergências: probe ACP do prepare não portado (hook `Check`); `redactText` parcial (scrub só de env do catálogo); ordem de env no save é alfabética (Bun usa ordem do objeto); status ordenado por registryId (Bun: ordem de inserção do Map); validação de entry do catálogo cobre schema, pacote npm/uv e binários, mas `producer`/`args` extras do schema Bun além dos campos lidos são tolerados como no parse estrutural.
