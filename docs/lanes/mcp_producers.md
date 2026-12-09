---
lane: mcp_producers
status: done
model: Muse Ember 1.1 Free (opencode-go/muse-ember-1.1-free)
session: ses_da3e42694ffexkKcfadjRobwA9
host: pc
updated: 2026-12-09T15:47:55-03:00
---

# Lane mcp_producers — produtores reais MCP (servers/access/sign-in)

Host: PC (brief; nproc 16; `/sys/class/thermal` existe em x86 — falso positivo,
mesmo achado da lane mcp_tail). Worktree
`/home/deivi/Projetos/OpenBot-Server-worktrees/go`, branch `go`, fork pin `5221b9a`.
Build/test focados na lane (GOMAXPROCS=4). Só arquivos novos com prefixo
`mcp_producers_` em `go/internal/teamapi/`; nada editado em `mcp_admin.go`,
`mcp_tail_caps.go`, `internal/mcp/*.go`, `daemon*.go`, `go.mod`, `bun/`, `rust/`.

## Auditoria (resumo; detalhe nos headers dos arquivos)

Bun headless não passa `mcpServers/mcpSignIns/mcpAccess` ao TeamApiServer →
rotas gated 400 não-anunciadas (fork `route-mcp*.ts`, `mcp-access-store.ts`,
`mcp-host-sign-ins.ts`, `main.ts` sem as opções). O Go já tinha o attach
`WithMCPTailCapabilities` com seams sem implementação. Esta lane shippa os
produtores reais atrás dessas seams: store persistente + validação Bun
(`normalizeMcpConfig`/`mcpConfigErrors`, limite 100, nome único/reservado,
gone-id) + masking/restore/owners/roles (`mcp-member-access.ts`,
`mcpAccessLevel`) + access com revision/prune (`McpAccessStore`) + sign-ins
por resource-key com fragmento `#account-` (`mcpOAuthAccountKey`) + sign-in-app
com segredo selado obk1 (paridade `McpOAuthStore` cifrado; nunca plaintext em
disco/resposta/log; sem cipher = recusa honesta, sem fallback).

## Marcos

- [x] Início + auditoria lida.
- [x] `go/internal/teamapi/mcp_producers_store.go` (682 ln) — `MCPProducersStore`
  (JSON 0600 via `store.WriteJSONAtomic`, load-once/commit-atômico, sanitize),
  normalização/validação, níveis/visibilidade, chaves de sign-in.
- [x] `go/internal/teamapi/mcp_producers_impl.go` (684 ln) — os 3 produtores
  (`MCPProducersServersProducer` CRUD+test, `MCPProducersAccessProducer`
  snapshot/set com stale→`ErrMCPTailAccessStale`, `MCPProducersSignInsProducer`
  start/status/cancel/list/sign-out + apps).
- [x] `go/internal/teamapi/mcp_producers_attach.go` (131 ln) — seams
  `MCPProducersLauncher`/`MCPProducersOAuth`, `MCPProducersDeps`, constructors
  nil-safe e attach `WithMCPProducers` (injeta no `MCPTailDeps` via
  `WithMCPTailCapabilities`).
- [x] `go/internal/teamapi/mcp_producers_test.go` (680 ln) — 7 testes herméticos.
- [x] gofmt/build/vet/test focados no PC (resultados abaixo).

Nota de concorrência: durante a lane, a lane paralela `mcp_wire` pousou
`mcp_wire.go` (`WithMCPWire`/`BuildMCPWireTailDeps`/`MCPWireRolesFunc`) montando
ESTES produtores a partir de userData — complementar, não duplicado; os testes
`TestMCPWire*` passam junto com os desta lane (ver abaixo). Não toquei neles.

## Implementado vs. adiado/bloqueado

Implementado (produtor real, com teste):
- Servers: CRUD persistente com ids `mcp-<uuid>`, normalização Bun, erros
  semânticos com textos EN do fork, limite 100, nome único, toggle/remove
  (remove idempotente p/ admin), owners, masking `use`, restore de masked
  secrets, test com stored-config p/ membro non-manage.
- Access: default `{agents:null,everyone:"use",roles:{}}`, snapshot
  admin-com-servers/membro-só-mine, set com revision (stale→409 do tail),
  dedupe de agents, prune p/ servidores existentes.
- Sign-ins (com OAuth injetado): list http-only visível, start/status/cancel
  delegados, flag `signedIn` persistida no status OK, sign-out via seam,
  chave resource+`#account-`.
- Sign-in-app: http-row obrigatório, clientId/scope trimados, segredo
  null=mantém/vazio=limpa (semântica Bun), selado com cipher, `secretSaved`
  no lugar do segredo.

Bloqueado (sem produtor no host — nada fabricado, condição de ativação):
- Probe real de `test` (launcher MCP stdio/http): sem ele a rota responde
  `{toolCount:0,error:"MCP server testing is not available on this host."}`.
  Ativação: implementar `MCPProducersLauncher` no coordenador.
- Fluxo OAuth browser (`mcp-sign-in-v1`/`-app-v1`): sem browser host/autoridade
  OAuth no Go hoje → attach passa `SignIns=nil` e as duas capabilities seguem
  gated 400. Ativação: implementar `MCPProducersOAuth` (tokens continuam atrás
  da seam, como o `McpOAuthStore` do Bun).
- `limitNewServer` do Bun (agentes do membro) e ids fixos agent-memory: sem
  produtor `newServerScope`/app-memory no host Go (divergências no header do
  store).

Anunciadas/não (com a fiação do coordenador abaixo, sem launcher/OAuth reais):
`mcp-servers-v1` + `mcp-access-v1` ANUNCIADAS (produtores reais de
store; `test` degradado honesto por chamada) e `mcp-sign-in-v1` +
`mcp-sign-in-app-v1` NÃO anunciadas (gated 400 até existir OAuth real) —
`mcp-many-servers-v1` segue anunciada; `mcp-accounts-v1`/`mcp-member-access-v1`
seguem def-only (sem rota+teste próprios das projeções laterais).

## Linhas do coordenador (fiação exata)

`go/internal/daemon/daemon.go` (imports `internal/store` e `internal/teamapi`
já presentes, linhas 41-42). Âncora atual (linhas 809-812; outras lanes podem
deslocar — ancorar pelo snippet):

```go
	// antes:
	d.router.WithMCPAdmin(teamapi.MCPAdminDeps{})
	if announced := d.router.WithMCPTailCapabilities(teamapi.MCPTailDeps{}); len(announced) > 0 {
		d.logf("daemon: mcp tail capabilities announced: %v", announced)
	}
	// depois (mount completo da lane paralela mcp_wire, preferido):
	d.router.WithMCPAdmin(teamapi.MCPAdminDeps{})
	if announced, err := d.router.WithMCPWire(teamapi.MCPWireDeps{
		UserData: userData,
		// Launcher: <probe MCP real quando existir; nil = test honesto-degradado>,
		// OAuth:    <browser OAuth real quando existir; nil = sign-in gated>,
		Roles: teamapi.MCPWireRolesFunc(userData),
	}); err != nil {
		d.logf("daemon: mcp wire mount failed (gated): %v", err)
	} else if len(announced) > 0 {
		d.logf("daemon: mcp capabilities announced: %v", announced)
	}
```

Alternativa equivalente sem `mcp_wire` (só esta lane): substituir o bloco por
`LoadMCPProducersStore(userData, cipher)` com
`cipher, _ := store.EnsureCipher(store.KeyPath(userData))` e
`d.router.WithMCPProducers(teamapi.MCPProducersDeps{Store: st, Roles: ...})`.
Ordem obrigatória: DEPOIS do `WithMCPAdmin`, uma vez só, e NÃO manter um
`WithMCPTailCapabilities(Deps{})` vazio depois (re-upsertaria os handlers
gated sobre os fiados). Arquivo corrompido/versão estranha no load → mount
gated + erro logado, nunca reset silencioso.

## Testes executados (PC, focados)

```sh
cd go
gofmt -w internal/teamapi/mcp_producers_*.go        # limpo (gofmt -l vazio)
GOMAXPROCS=4 go build ./internal/teamapi ./internal/mcp   # ok
GOMAXPROCS=4 go vet ./internal/teamapi ./internal/mcp     # ok
GOMAXPROCS=4 go test ./internal/teamapi ./internal/mcp -run 'MCP' -count=1
GOMAXPROCS=4 go test ./internal/teamapi -run 'TestMCPProducers' -count=1 -race
```

Resultado: PASS — 7 testes novos (`...StoreRoundTripNormalizationValidation`,
`...MaskingOwnersAndLevels`, `...AccessRevisionAndPrune`,
`...SignInFlowAndApps`, `...SignInAppWithoutCipherRefusesSecret`,
`...AttachAnnounceMatrix`, `...CorruptStoreStaysGated`), todos verdes também
com `-race`; vizinhos `TestMCPAdmin*` (5), `TestMCPTail*` (8) e `TestMCPWire*`
(lane paralela) verdes; `ok teamapi 0.079s`, `ok mcp 0.030s`. Um teste pegou e
corrigiu um bug real (snapshot admin sem o mapa `servers`). Observação: no meio
da sessão um arquivo de outra lane quebrou transitoriamente o setup do pacote
(`marketplace_remote_test.go`, ciclo via `account`) — corrigido pela lane dona;
reexecução final verde como acima.

## Rascunho p/ `docs/go-migration-prompt.md` (Progresso)

> MCP producers (lane mcp_producers): produtores reais atrás das seams do
> `mcp_tail` — store JSON 0600 único (servers/access/owners/sign-ins/apps) com
> validação/normalização Bun, masking+restore+owners+roles p/ membros, access
> revisionado com prune, sign-ins por resource-key `#account-` e segredo de
> sign-in-app selado obk1 (nunca plaintext). Seams injetáveis de launcher
> (probe de test) e OAuth (browser flow) com fakes nos testes; sem launcher o
> test responde erro honesto, sem OAuth `mcp-sign-in-v1`/`-app-v1` seguem
> gated. Com a fiação do coordenador (`WithMCPWire`/`WithMCPProducers` após
> `WithMCPAdmin`, substituindo o tail vazio), `mcp-servers-v1`+`mcp-access-v1`
> anunciam. 7 testes herméticos verdes (+race), build/vet focados ok.

## Riscos/divergências honestas

- Store único JSON 0600 vs SQLite+2 preference files+envelope cifrado do Bun;
  configs de servidor em plaintext no arquivo (paridade com as colunas SQLite
  do Bun), só o segredo OAuth é selado. Linha ilegível no load é descartada
  (Bun desliga a linha) — arquivo só é escrito por este produtor.
- Normalização de URL p/ chaves de sign-in via `net/url` (Bun usa o
  serializador JS): entradas iguais geram chaves iguais; grafias exóticas
  podem divergir do Bun.
- Membro com role desconhecido (`""`) e MemberID remoto é tratado como
  sujeito-membro (nunca admin por omissão); só o socket local (sem MemberID)
  é full-sight — desvio consciente do modelo de peers do Go, documentado.
- Sem launcher real, anunciar `mcp-servers-v1` carrega o test degradado: é a
  leitura desta lane (gate Bun = presença da opção; CRUD real), mas o
  orquestrador pode optar por exigir launcher antes de anunciar — nesse caso
  basta adiar a fiação dos producers até a seam existir (attach com deps
  vazias mantém o gated atual).
- Erros semânticos de save voltam 400 com o texto Bun (`errInvalid`); o Bun
  mapeia `McpServerError` como falha de lifecycle — divergência de status
  documentada, sem texto fabricado.
