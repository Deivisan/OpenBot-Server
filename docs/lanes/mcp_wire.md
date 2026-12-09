---
lane: mcp_wire
status: done
model: Muse Ember 1.1 Free (opencode-go/muse-ember-1.1-free)
session: ses_da3e18e03ffecUmnqb55GlSw4j
host: pc
updated: 2026-12-09T15:46:39-03:00
---

# Lane mcp_wire — fiação dos produtores MCP no MCPTailDeps

Host: PC (brief; nproc 16; `/sys/class/thermal` existe em x86 — falso
positivo, mesmo achado das lanes mcp_tail/mcp_producers). Worktree
`/home/deivi/Projetos/OpenBot-Server-worktrees/go`, branch `go`.
Build/test focados permitidos (GOMAXPROCS=4). Somente arquivos novos com
prefixo `mcp_wire_` em `go/internal/teamapi/`; nada de editar
`mcp_producers_*.go`, `mcp_tail_caps.go`, `mcp_admin.go`, `daemon*.go`, `go.mod`.

## Início (auditoria lida, código ainda não escrito)

Leitura: `AGENTS.md`; `docs/lanes/mcp_producers.md` (store único
`openbot-mcp-producers-v1.json` 0600, produtores reais, seams
launcher/OAuth injetáveis; `WithMCPProducers` já existe em
`mcp_producers_attach.go` mas exige store JÁ carregado e cipher já
montado pelo coordenador); `mcp_tail_caps.go` (`MCPTailDeps` +
`WithMCPTailCapabilities` com pair gates Bun: access = servers+access,
sign-in/sign-in-app = servers+signIns, many-servers por fallthrough);
`mcp_admin.go` (15 rotas gated + many anunciado); daemon hoje em
`daemon.go:809-812` chama `WithMCPAdmin` + `WithMCPTailCapabilities`
com deps VAZIAS (tudo gated); `internal/store` (`EnsureCipher`/
`KeyPath` obk1); `AgentAccessStore{Path: filepath.Join(dir,
AgentAccessFileName)}.Load().Roles` (precedente em
`agent_access_routes.go:111-113`); `internal/mcp` é a bridge do agente
com token — NÃO é produtor destas rotas e não será usado.

### Desenho decidido

Helper único para o coordenador montar store+producers sem fiação
espalhada no daemon:

| Peça | Papel |
|---|---|
| `MCPWireDeps` | UserData \| Store pré-carregado (precedência), Cipher opcional, Launcher/OAuth opcionais, Roles |
| `LoadMCPWireStore(dir, cipher)` | embrulha `LoadMCPProducersStore` (arquivo corrupto/alheio = erro) |
| `MCPWireRolesFunc(userData)` | monta o `AgentAccessStore` do userData e devolve `Load().Roles` |
| `BuildMCPWireTailDeps(...)` | derivação pura store+seams → `MCPTailDeps` via construtores `NewMCPProducers*` (nil store ⇒ tudo nil, sem produtor fabricado) |
| `MCPWireDerivedCapabilities(tail)` | espelho determinístico dos pair gates do tail attach (oráculo dos testes) |
| `(*Router).WithMCPWire(deps)` | resolve store (pré-carregado > userData+cipher derivado via `EnsureCipher(KeyPath)`) e injeta via `WithMCPTailCapabilities`; QUALQUER falha (sem fonte/sem cipher/arquivo corrupto) ⇒ attach gated vazio + erro retornado, nunca anuncia sem produtor |

Anúncio esperado: store carrega ⇒ `mcp-servers-v1` + `mcp-access-v1`
(+ `mcp-many-servers-v1` já anunciada); com OAuth fake/real ⇒
+ `mcp-sign-in-v1` + `mcp-sign-in-app-v1`. Sem OAuth, sign-ins ficam
gated (honesto); sem launcher, `test` degrada por chamada. Sem cipher,
save de sign-in-app com segredo é recusado pelo produtor (sem fallback
plaintext).

## Marcos

- [x] Início + auditoria lida (este arquivo).
- [x] `mcp_wire.go` — deps, derivação, attach gated.
- [x] `mcp_wire_test.go` — testes herméticos (TempDir, fakes, cipher temp).
- [x] gofmt/build/vet/test focados no PC (resultados abaixo).

## Entrega (arquivos)

- `go/internal/teamapi/mcp_wire.go` — `MCPWireDeps`, `LoadMCPWireStore`,
  `MCPWireRolesFunc(userData)`, derivação pura `BuildMCPWireTailDeps`,
  espelho `MCPWireDerivedCapabilities` e o attach
  `(*Router).WithMCPWire(deps) ([]string, error)`: store pré-carregado
  vence; senão carrega de `UserData` com cipher derivado via
  `store.EnsureCipher(store.KeyPath(userData))`; qualquer falha de
  montagem anexa deps VAZIAS via `WithMCPTailCapabilities` (estado
  gated idêntico ao de hoje) e devolve o erro — nunca anuncia sem
  produtor. Launcher/OAuth são pass-through (nil = degradação honesta
  do `test` / sign-ins gated, semântica da lane mcp_producers).
- `go/internal/teamapi/mcp_wire_test.go` — 6 testes (11 com subtestes),
  todos herméticos (TempDir, fakes de launcher/OAuth, cipher gerado no
  scratch dir; marcador de segredo sintético asserido AUSENTE da
  resposta e do plaintext do arquivo; envelope selado aberto de volta
  confere):
  1. `TestMCPWireDerivationMatchesAnnouncement` — derivação == anúncio
     real do tail attach nos 4 níveis de completude + guarda typed-nil.
  2. `TestMCPWireRolesFuncMountsAccessStore` — monta o AgentAccessStore
     do userData; dir vazio/sem fonte = nil.
  3. `TestMCPWireAttachFromUserDataAnnouncesServersAccessNotSignIn` —
     mount completo do daemon (admin → wire), persistência 0600 +
     reload, `test` sem launcher honesto, sign-ins gated 400.
  4. `TestMCPWireAttachWithOAuthAnnouncesAllAndSealsSecret` — anuncia
     os 4 grupos, segredo selado em disco, launcher fake responde.
  5. `TestMCPWireCipherlessStoreRefusesSecretButServesRest` — store
     sem cipher recusa save com segredo (400), save sem segredo serve.
  6. `TestMCPWireAttachGatedOnMountFailure` (sem fonte; arquivo
     corrupto) + `TestMCPWireRolesPassThroughAndIdempotentAttach`.

## Testes executados (PC)

- `gofmt -l` nos 2 arquivos: limpo. `GOMAXPROCS=4 go build
  ./internal/teamapi/` na árvore real: **OK**.
- `go vet`/`go test` do pacote na árvore real são bloqueados por
  import cycle PRÉ-EXISTENTE de outra lane: `marketplace_remote_test.go`
  (untracked) importa `internal/account`, que importa `teamapi`
  ("import cycle not allowed in test"). Não toquei no arquivo.
- Verificação em cópia scratch byte-idêntica do módulo
  (`/tmp/opencode/mcpwire/go`, removido o test cycleado SÓ na cópia):
  `go vet ./internal/teamapi/` **OK**;
  `go test ./internal/teamapi/ -run TestMCPWire -count=1 -v` →
  **PASS (6 testes, 11 casos c/ subtestes)**;
  regressão `-run 'TestMCPTail|TestMCPAdmin|TestMCPWire'` → **ok 0.153s**.

## Linhas do coordenador (daemon — NÃO aplicadas por esta lane)

Âncora atual `go/internal/daemon/daemon.go:809-812`:

```go
	d.router.WithMCPAdmin(teamapi.MCPAdminDeps{})
	if announced := d.router.WithMCPTailCapabilities(teamapi.MCPTailDeps{}); len(announced) > 0 {
		d.logf("daemon: mcp tail capabilities announced: %v", announced)
	}
```

Substituir o bloco inteiro por:

```go
	d.router.WithMCPAdmin(teamapi.MCPAdminDeps{})
	if announced, err := d.router.WithMCPWire(teamapi.MCPWireDeps{
		UserData: d.userData,
		Roles:    teamapi.MCPWireRolesFunc(d.userData),
		// Launcher e OAuth ficam nil nesta fiação: sem probe MCP real o
		// test degrada honesto por chamada; sem browser OAuth os
		// sign-ins (mcp-sign-in-v1/-app-v1) ficam gated. Preencher as
		// seams quando os produtores reais existirem.
	}); err != nil {
		d.logf("daemon: mcp wire unavailable (gated): %v", err)
	} else if len(announced) > 0 {
		d.logf("daemon: mcp wire capabilities announced: %v", announced)
	}
```

⚠️ Remover o attach vazio: um `WithMCPTailCapabilities(MCPTailDeps{})`
DEPOIS do `WithMCPWire` re-upserta os handlers gated por cima dos
reais (mesmo upsert in-place). Com a troca, o esperado em log é
`[mcp-servers-v1 mcp-access-v1]` (many-servers já anunciada pelo
admin); sign-in só anuncia quando o coordenador injetar OAuth real.

## Anúncio de capability

Esta lane não anuncia nada por si: quem monta as deps é o wire, quem
anuncia é `WithMCPTailCapabilities` (pair gates do Bun). Com store
montada, `mcp-servers-v1`+`mcp-access-v1` anunciam sobre produtor
real + rota + teste (teste 3 acima). `mcp-sign-in-v1`/
`mcp-sign-in-app-v1` só com OAuth injetado (teste 4 usa fake; em
produção segue gated honesto até existir o seam real).
`mcp-accounts-v1`/`mcp-member-access-v1` seguem def-only, como no tail.

## Rascunho p/ docs/go-migration-prompt.md (Progresso)

> Lane `mcp_wire` (2026-12-09): fiação coordenador dos produtores MCP
> da lane `mcp_producers` — `teamapi.MCPWireDeps` + `(*Router).WithMCPWire`
> montam store (`openbot-mcp-producers-v1.json`), cipher obk1 e roles
> do agent-access a partir do userData e injetam no `MCPTailDeps` via
> `WithMCPTailCapabilities`, com attach gated em qualquer falha de
> montagem (erro retornado, nada anunciado sem produtor). 6 testes
> herméticos de derivação==anúncio, selagem de segredo do sign-in-app
> e degradação sem cipher/launcher/OAuth — verdes no PC (vet+test na
> cópia scratch; na árvore real o pacote está bloqueado pelo import
> cycle de `marketplace_remote_test.go`, outra lane). Falta só a troca
> do bloco no daemon (linhas do coordenador no relatório da lane):
> servers+access anunciam com a fiação; sign-ins aguardam o seam OAuth.

## Riscos/divergências honestas

- `WithMCPWire` com `UserData` deriva o cipher via `EnsureCipher`,
  que CRIA `secret-storage.key` (0600) no primeiro uso — mesmo padrão
  já usado pelo daemon p/ connectors/vault; documentado no código.
- `MCPWireDerivedCapabilities` é espelho de teste do tail attach;
  se os pair gates mudarem em `mcp_tail_caps.go`, o espelho quebra o
  teste (intenção: drift visível). Código de produção nunca anuncia
  por ele.
- A lane `mcp_producers` ainda não tem `*_test.go` próprio (relatório
  dela em `in_progress`); os produtores foram exercitados aqui via
  wire (save/list/test/sign-in-app), mas a cobertura fina deles fica
  para o fechamento daquela lane.
- Nada de rede/segredo real usado; `internal/mcp` (bridge com token)
  deliberadamente fora, como manda o header de `mcp_admin.go`.
