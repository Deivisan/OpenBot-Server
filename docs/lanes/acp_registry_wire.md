---
lane: acp_registry_wire
status: done
model: Muse Ember 1.1 Free (muse-ember-1.1-free)
session: ses_da3f921eaffeHgC2n4KUrjBJou
host: pc
updated: 2026-12-09T18:21:53Z
---

# Lane acp_registry_wire — produtor do seam `ACPRegistryCustomAgents`

- Início: leitura de AGENTS.md, relatório `docs/lanes/acp_registry.md` (seam sem produtor; sem ele as 6 rotas respondem o 400 gated e `acp-registry-v1` não é anunciada), contrato `acp-registry-v1.ts` + `custom-agents-v1.ts` no fork @5221b9a, Go existente (`internal/teamapi/acp_registry.go`, `internal/acp/acp_registry_catalog.go`, `acp_registry_prepare.go`, `internal/store/{jsonstore,obk1,paths}.go`, `internal/daemon/admin.go`).
- Host: PC (16 cores AMD, brief manda compilar/testar focado). Branch `go`.
- Objetivo: arquivos NOVOS com prefixo `acp_registry_wire_` em `go/internal/teamapi/`; store de custom agents implementando `ACPRegistryCustomAgents` (List/SaveIfUnchanged/Remove); helper `ACPRegistryWiring` (Catalog+Installer+Agents+Dir) com `Attach(router)`; anunciar `acp-registry-v1` só com os 4 seams ligados (gate `wired()` já existente em `acp_registry.go`).
- Semântica Bun lida no fork: `src/main/custom-agent-store.ts` (arquivo `<userData>/custom-agents.json`, `version:1`, env sealed via cipher, mergeEnv, keepsSecret, limite 16, read-only em arquivo inválido), `src/main/custom-agent-changes.ts` (saveIfUnchanged: binding command+args, env = novos + antigos null, preserva name/usagePrompt do atual; save: id novo inválido; remove: notSaved; reload → restarted/skipped-busy/not-running), `src/main/acp-registry.ts` (rollbacks que dependem do binding).
- Desenho: `acp_registry_wire_agents.go` (store JSON 0600 atômico via `store.WriteJSONAtomic`, secrets selados com `store.Cipher` Seal/Open base64-obk1 — mesmo formato do Bun; cipher nil + valores → erro noSecureStorage honesto; mutex único serializa tudo; arquivo relido por operação), `acp_registry_wire.go` (`ACPRegistryWiring`/`NewACPRegistryWiring`/`Attach`), `acp_registry_wire_test.go` (herméticos TempDir).
- Marco: relatório criado antes de codar.
- Divergências previstas a documentar: (1) runtime reload do Bun (`AgentService.reloadCustomAgents`) não existe no Go — hook `Reload` opcional injetável; nil = `"not-running"` honesto. (2) resolver de comando usa `exec.LookPath`/arquivo executável, não a PATH de login shell do Bun. (3) `custom-agents-v1` continua gated 400 em misc_admin: este store NÃO anuncia essa capability (sem spawner no host Go) — só destrava `acp-registry-v1`.

## Entrega (2026-12-09T18:22Z)

Arquivos criados:

- `go/internal/teamapi/acp_registry_wire_agents.go` — `ACPRegistryWireAgents` implementando `ACPRegistryCustomAgents` (List/SaveIfUnchanged/Remove) + `Save`/`Get`/`Config` extras: arquivo `<userData>/custom-agents.json` version 1 espelhando `custom-agent-store.ts` (env selado base64-obk1 via `store.Cipher`, mergeEnv, keepsSecret, limite 16, read-only em arquivo inválido), binding/env-rewrite de `custom-agent-changes.ts` (name/usagePrompt preservados, nomes salvos reenviados null), mutex único, escrita atômica 0600 via `store.WriteJSONAtomic`, resolver de comando (path/~/LookPath, falha → nil).
- `go/internal/teamapi/acp_registry_wire.go` — `ACPRegistryWiring` + `NewACPRegistryWiring(dir)` (monta Dir+`acp.HTTPCatalog`+`acp.RealRegistryInstaller`+store com cipher do userData; erro se dir vazio/cipher falhar) + `Attach(router)` com latch `sync.Once` delegando a `WithACPRegistryCapabilities`.
- `go/internal/teamapi/acp_registry_wire_test.go` — 9 testes herméticos (TempDir, cipher real em TempDir, fakes de catálogo/installer da lane anterior): round-trip+persistência+sealed sem plaintext+0600, remove/notSaved, binding (presença/comando) + env rewrite + keepsSecret, tabela de erros (id builtin, comando, args, env inválido/duplicado/missing, sem cipher, 17º agente, ctx cancelado), read-only (garbage/version2/sem agents), hook Reload (restarted/inválido/falha pós-persistência), concorrência (16 paralelos + mesmo id), wiring e2e install→installed→Config selado, gated incompleto (zero wiring 400, nil-safe, produção anuncia sem rede no attach).

Implementado vs bloqueado:

- Implementado: produtor completo do seam; com Catalog+Installer reais o `wired()` existente anuncia `acp-registry-v1` (só com os 4 seams — `Dir`+`Catalog`+`Installer`+`Agents`). Sem rede real em teste (fakes; HTTP só em tempo de request via `HTTPCatalog`).
- **Anunciada: SIM, mas só após a fiação do coordenador** (abaixo) — esta lane não edita `daemon/admin.go`, então até o merge a capability segue off no daemon. `custom-agents-v1` continua NÃO anunciada (sem spawner de custom agents no host Go; misc_admin mantém o 400 gated; o `Config` do store é o insumo do futuro spawner).
- Reload de runtime (`restarted`/`skipped-busy` do Bun) adiado como hook `Reload` opcional: nil = `not-running` honesto; nenhum produtor Go de reload existe hoje.
- Probe ACP pós-prepare (`checkAcpAgent`) segue hook `Check` do installer da lane anterior — fora do escopo, sem passe fabricado.

Testes executados (PC, focados; worktree compartilhado teve quebras transitórias de outras lanes já corrigidas pelos donos):

- `gofmt -w` nos 3 arquivos — ok (`gofmt -l` vazio).
- `GOMAXPROCS=4 go build ./internal/teamapi ./internal/acp` — ok (exit 0). `go vet ./internal/teamapi ./internal/acp` — ok (exit 0).
- `GOMAXPROCS=4 go test ./internal/teamapi -run 'TestACPRegistryWire' -count=1 -v` — **9/9 PASS** (0,034 s).
- `GOMAXPROCS=4 go test ./internal/teamapi -run 'TestACPRegistry' -count=1` — **ok** (wire + os 10 originais).
- `GOMAXPROCS=4 go test -race ./internal/teamapi -run 'TestACPRegistryWireConcurrency' -count=1` — **ok**.

Linhas do coordenador (após misc admin, `go/internal/daemon/admin.go` linhas atuais 305–308):

```go
attachedMiscAdmin := d.router.WithMiscAdminCapabilities(teamapi.MiscAdminDeps{
	Dir: d.userData,
})
d.logf("daemon: misc admin attached: %v", attachedMiscAdmin)
// >>> INSERIR AQUI (antes do `if attached := skillsWiring.Attach...`, linha 309):
acpRegistryWiring, err := teamapi.NewACPRegistryWiring(d.userData)
if err != nil {
	d.logf("daemon: acp registry unavailable: %v", err)
	acpRegistryWiring = &teamapi.ACPRegistryWiring{} // gated 400 honesto, sem anúncio
}
if attached := acpRegistryWiring.Attach(d.router); len(attached) > 0 {
	d.logf("daemon: acp registry attached: %v", attached)
}
```

Sem import novo (`teamapi` já importado na linha 29). `NewACPRegistryWiring` garante a chave obk1 em `<userData>/secret-storage.key` via `store.EnsureCipher` (idempotente, mesma chave dos demais stores). Nenhum outro attach chama `WithACPRegistryCapabilities`/o wiring hoje (grep em `internal/daemon` vazio). Para injetar probe ACP no installer ou gate de remoção: `acpRegistryWiring.Deps.Installer = &acp.RealRegistryInstaller{Check: ...}` antes do `Attach`.

Rascunho para `docs/go-migration-prompt.md` (Progresso):

> Lane `acp_registry_wire`: store de custom agents (`<userData>/custom-agents.json`, env selado obk1, binding/mergeEnv/keepsSecret do Bun) implementando o seam `ACPRegistryCustomAgents` da lane `acp_registry`, mais `ACPRegistryWiring`/`Attach` montando Catalog+Installer+Agents+Dir. Com a fiação de 8 linhas no `daemon/admin.go` (após misc admin) o gate existente anuncia `acp-registry-v1`. `custom-agents-v1` segue gated (sem spawner); reload de runtime fica como hook opcional (`not-running` honesto). 9 testes herméticos novos verdes (build/vet/race focados ok).

Riscos/divergências honestas: (1) reload de runtime não portado — install reporta `not-running` até existir spawner/reload no Go; agentes salvos só viram executáveis quando esse produtor existir (`Config` já expõe env aberto). (2) Resolução de comando usa PATH do processo, não login shell do Bun — `resolvedCommand` pode divergir em ambientes com PATH de sessão pobre. (3) Arquivo relido por operação (≤16 agents, irrelevante); edição externa concorrente ao processo é vista na próxima operação, igual ao espírito do store Bun em memória. (4) Validação de load aproxima o schema zod (ids/comando vazios ⇒ read-only); campos extras no JSON são tolerados como no zod default.
