---
lane: mcp_tail
status: done
model: Muse Ember 1.1 Free (opencode-go/muse-ember-1.1-free)
session: unknown
host: pc
updated: 2026-12-09T15:09:49-03:00
---

# Lane mcp_tail — MCP tail capabilities (served-not-announced)

Host detectado: PC (`deivihome`, Ryzen 7 5700G, 16 threads, x86_64; `/sys/class/thermal`
existe em qualquer Linux x86 — falso positivo p/ celular; PATH é o do PC e o brief
confirma PC). Worktree `/home/deivi/Projetos/OpenBot-Server-worktrees/go`, branch `go`,
fork pin `5221b9a`. Compilação/teste focados na lane permitidos (GOMAXPROCS=4).

## Início (auditoria lida, código ainda não escrito)

Leitura feita: `AGENTS.md`; `docs/go-parity-inventory.md` §mcp (linhas 359-366),
§9 linha 611, §10.5/§11-L4; contratos `mcp-v1.ts`, `mcp-access-v1.ts`,
`mcp-sign-in-v1.ts`, `mcp-sign-in-app-v1.ts`, `mcp-many-servers-v1.ts` (+
`ipc-mcp-servers.ts`, `mcp-accounts.ts`, `current.ts:369-370`); Bun
`src/main/team-api/route-mcp.ts`, `route-mcp-access.ts`, `route-mcp-sign-in.ts`,
`route-mcp-sign-in-app.ts`, `mcp-member-access.ts`, gates em
`team-api-server.ts:3595-3628` (fallthrough `:3891`), headless `main.ts:662,1088-1167`
(sem opções `mcpServers/mcpSignIns/mcpAccess/mcpServerOwners`); Go existente
`internal/teamapi/mcp_admin.go` (+test), `internal/mcp/mcp.go` (bridge com Bearer),
`internal/daemon/daemon.go:694` (já fia `WithMCPAdmin`).

### Auditoria por capability (resumo; detalhe no header de `mcp_tail_caps.go`)

| Capability | Rotas contrato | Go hoje | Handler | Produtor Go | Bun headless | Decisão |
|---|---|---|---|---|---|---|
| `mcp-servers-v1` (base `mcp-v1.ts`) | 5 (`/v1/mcp-servers*`) | sim, gated | 400 nomeado | NÃO (sem store/spawner de configs do usuário; bridge `internal/mcp` é token-bearing, shape `acp.MCPServer`) | gated-off | 400 honesto, não anuncia |
| `mcp-access-v1` | 2 (`/v1/mcp-access*`) | sim, gated | 400 nomeado | NÃO (sem `McpAccessControl`/owners/roles) | gated-off | 400 honesto, não anuncia |
| `mcp-sign-in-v1` | 5 (`/v1/admin/mcp-servers/sign-in*`, `sign-out`, `sign-ins`) | sim, gated | 400 nomeado | NÃO (sem `McpHostSignIns`/fluxo OAuth browser) | gated-off | 400 honesto, não anuncia |
| `mcp-sign-in-app-v1` | 3 (`sign-in-app*`) | sim, gated | 400 nomeado | NÃO (mesmo store de sign-ins) | gated-off | 400 honesto, não anuncia |
| `mcp-many-servers-v1` | nenhuma (side projection, limite 32→100) | def + anunciada | — | projeção pura (codec) | anunciada (fallthrough) | manter anunciada (paridade Bun) |
| `mcp-accounts-v1` | nenhuma (side projection `#account-`) | def, não anunciada | — | NÃO (store de sign-ins) | gated-off (par servers+signIns) | def-only, não anuncia nesta lane |
| `mcp-member-access-v1` | nenhuma (visibilidade/masking) | def, não anunciada | — | NÃO (owners store) | gated-off (par servers+owners) | def-only, não anuncia nesta lane |

Achado central: `mcp_admin.go` (onda anterior, já fiado no daemon) já registra as
15 rotas gated e anuncia só `mcp-many-servers-v1`. Esta lane NÃO duplica rotas:
cria `WithMCPTailCapabilities` no padrão `agent_tail_caps.go` — declara/consolida
defs, faz upsert das mesmas 15 rotas (gated idêntico quando seam=nil; handler real
delegando ao seam quando produtor real for fiado), e anuncia apenas com
rota+produtor+teste, espelhando os pares de gate do Bun. Nenhum produtor fabricado:
seams são interfaces sem implementação shipada; daemon atual passa deps vazias →
comportamento idêntico ao de hoje.

## Marcos

- [x] Início + auditoria lida (este arquivo).
- [x] `go/internal/teamapi/mcp_tail_caps.go` — seams `MCPTailServersProducer`/
  `MCPTailAccessProducer`/`MCPTailSignInsProducer` (sem implementação shipada),
  decoders dos codecs pinados (config exata 11 campos + bounds UTF-16, access
  snapshot/set, sign-in/app), handlers com peer-claim gate + limite 32/100 (409),
  attach `WithMCPTailCapabilities` com upsert sobre as rotas do `WithMCPAdmin`.
- [x] `go/internal/teamapi/mcp_tail_test.go` — 8 testes herméticos (fakes).
- [x] gofmt/build/vet/test focado no PC (resultados abaixo).

## Implementado vs. adiado/bloqueado

Implementado:
- Auditoria por capability (tabela acima + header de `mcp_tail_caps.go` com
  evidência arquivo:linha do fork e do Go).
- `WithMCPTailCapabilities(MCPTailDeps)` declara defs das 7 capabilities
  (`mcp-servers-v1`, `mcp-access-v1`, `mcp-sign-in-v1`, `mcp-sign-in-app-v1`,
  `mcp-many-servers-v1`, `mcp-accounts-v1`, `mcp-member-access-v1`), faz upsert
  das 15 rotas (nunca duplica as do `WithMCPAdmin`) e anuncia só com
  rota+produtor+teste, espelhando os pares de gate do Bun
  (`team-api-server.ts:3612,3619-3628`, fallthrough `:3891`).
- Sem seam → handler gated idêntico ao de `mcp_admin.go` (400
  `MCP servers are not supported by this connection.`, peer-independent, sem
  flag Admin). Com seam → handlers reais: validação de shape dos codecs,
  peer-claim gate (access exige servers+access), 409 de limite (32/100),
  409 stale no access-set, 400 `Invalid MCP access change.` p/ servidor
  desconhecido, set do access com `Admin:true` só quando fiado.

Bloqueado (sem produtor real no host — nada fabricado):
- `mcp-servers-v1`: sem store/spawner de configs do usuário; bridge
  `internal/mcp` é token-bearing (vazaria o Bearer). Ativação: produtor de
  configs persistidas atrás de `MCPTailServersProducer`.
- `mcp-access-v1`: sem `McpAccessControl` nem owners/roles. Ativação:
  `MCPTailAccessProducer` (+ o par servers).
- `mcp-sign-in-v1`/`mcp-sign-in-app-v1`: sem `McpHostSignIns` (fluxo OAuth).
  Ativação: `MCPTailSignInsProducer` (+ o par servers).
- `mcp-accounts-v1`/`mcp-member-access-v1`: defs declaradas, não anunciadas
  nesta lane (sem rota+teste próprios; masking/visibilidade e fragmentos
  `#account-` são semântica do produtor). Decisão de anunciar é da lane do
  produtor.

Anunciadas/não: com deps vazias (fiação atual) NADA muda — só
`mcp-many-servers-v1` (já anunciada pelo `WithMCPAdmin`, fallthrough do Bun).
Com os três seams fiados pelo coordenador: `mcp-servers-v1`, `mcp-access-v1`,
`mcp-sign-in-v1`, `mcp-sign-in-app-v1` (+ many). Accounts/member-access nunca
por este attach.

## Linhas do coordenador (fiação exata)

Em `go/internal/daemon/daemon.go`, bloco Providers/MCP gated, logo DEPOIS da
linha atual 709 (âncora pelo snippet; outras lanes podem deslocar a linha):

```go
	// antes (linha 709):
	d.router.WithMCPAdmin(teamapi.MCPAdminDeps{})
	// depois:
	d.router.WithMCPAdmin(teamapi.MCPAdminDeps{})
	d.router.WithMCPTailCapabilities(teamapi.MCPTailDeps{}) // seams reais só com produtor de verdade
```

Ordem obrigatória: `WithMCPTailCapabilities` DEPOIS de `WithMCPAdmin` (upsert
assume as rotas gated já registradas; a ordem inversa duplicaria linhas —
`lookupLocked` acha a primeira, mas a tabela ficaria suja). NÃO passar fakes de
teste. Quando um produtor real existir, preencher o campo correspondente do
`MCPTailDeps` (pares do Bun: Access/SignIns só anunciam junto com Servers).
Opcional p/ log: `d.logf("daemon: mcp tail attached: %v", ...)` sobre o retorno
(nomes recém-anunciados por aquela chamada).

## Testes executados (PC, focados)

```sh
cd go
GOMAXPROCS=4 go build ./internal/teamapi ./internal/mcp   # ok (exit 0)
GOMAXPROCS=4 go vet ./internal/teamapi ./internal/mcp     # ok (exit 0)
GOMAXPROCS=4 go test ./internal/teamapi ./internal/mcp -run 'TestMCPTail|TestMCPAdmin' -count=1 -v
```

Resultado: PASS — 8 testes novos (`TestMCPTailEmptyDepsStayGatedAfterMCPAdmin`,
`TestMCPTailAloneRegistersGatedRoutes`, `TestMCPTailGatedRefusalIsPeerIndependent`,
`TestMCPTailWiredProducersAnnounceAndServe`, `TestMCPTailShapeValidation`,
`TestMCPTailPeerCapabilityGate`, `TestMCPTailListLimit`,
`TestMCPTailPartialWiringPairs`), todos `--- PASS`; os 5 `TestMCPAdmin*`
existentes seguem verdes; `internal/mcp` sem testes sob o filtro.
`ok github.com/Deivisan/OpenBot-Server/go/internal/teamapi 0.015s`.

## Rascunho p/ `docs/go-migration-prompt.md` (Progresso)

> MCP tail (lane mcp_tail): auditoria fecha as 7 capabilities MCP — base
> `mcp-servers-v1`, `mcp-access-v1`, `mcp-sign-in-v1`, `mcp-sign-in-app-v1`
> seguem gated 400 não-anunciadas (sem produtor: sem store de configs,
> access store ou sign-in state machine; bridge interna é token-bearing e
> não é producer), `mcp-many-servers-v1` anunciada (fallthrough Bun),
> `mcp-accounts-v1`/`mcp-member-access-v1` def-only. Novo attach
> `WithMCPTailCapabilities` (upsert sobre `WithMCPAdmin`, anúncio só com
> rota+produtor+teste espelhando os pares de gate do Bun) com seams de
> produtor tipados e 8 testes herméticos verdes; fiação no daemon é 1 linha
> DEPOIS do `WithMCPAdmin`, com deps vazias até existir produtor real.

## Riscos/divergências honestas

- Handlers reais delegam aos seams; a projeção caller-visible (visibilidade
  por membro, masking de secrets, restore de masked secrets, fragmentos
  `#account-`) é contrato do produtor (documentado no header) — o route layer
  não fabrica essa semântica. Fiar um produtor pass-through exporia configs
  completas a qualquer peer; só fiar com produtor que honre o contrato.
- Decoders Go rejeitam chaves extras (`decodeExactBody`); os codecs Bun
  (`fields`/`sparseRecord`) as descartam. Divergência documentada, só aperta.
- Limite da lista: com peer sem lista de claims (socket local) vale o teto
  frozen 32 — um produtor real com >32 configs serviria 409 localmente até o
  claim `mcp-many-servers-v1` chegar (espelha o peer Bun sem a capability).
- `mcp_tail_caps.go` tem 1172 linhas (auditoria + seams + 15 handlers);
  nenhuma implementação de produtor shipada, de propósito.
