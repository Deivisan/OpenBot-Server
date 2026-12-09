---
lane: browser_tail
status: done
model: Muse Ember 1.1 Free (opencode-go/muse-ember-1.1-free)
session: ses_da40953feffeG0zHqZDruE3fV3
host: pc
updated: 2026-12-09T18:06:50Z
---

# browser_tail — browser-secret-vault-v1, browser-vault-skip-v1, remote-chat-content-v1

## Início
- Host PC (brief), worktree `/home/deivi/Projetos/OpenBot-Server-worktrees/go`, branch `go`.
- Só arquivos novos `go/internal/teamapi/browser_tail_*`. Não editar `browser_empty.go`,
  `teamapi.go`, `daemon*.go`, `go.mod`.
- Lendo: contratos fork @ pin, inventory §browser/§remote-screen, Bun HeadlessBrowserHost,
  Go `browser_empty.go`, `DeclareBrowserVaultSkipCapability`, daemon.go.

## Marcos
- (início) relatório criado.
- (leitura) Contratos @5221b9a lidos. Achados:
  - `browser-secret-vault-v1`: rota `POST /v1/browser-secrets/respond-and-save`,
    codec fields{requestId,isRequestId; agentId identifier; secret string(4096)} -> empty.
    Bun route-agents: gates handoff+vault claims, força decision submit, chama
    `respondToBrowserSecret({saveToVault:true})` (attention-registry salva typed password
    via `#saveTypedPassword` quando method=password e submit ok), inativo -> 409, sucesso 200 {}.
    Bun headless anuncia (passa vault) mas sem browser não há pending secret => 409 na prática.
    Go: `browser_empty.go` já serve a rota sempre 409 e NÃO anuncia. Falta o seam.
  - `browser-vault-skip-v1`: sem rotas; projeção já existe em `vault_skip_browsing.go`
    (`RestoreBrowserVaultSkip`, `DeclareBrowserVaultSkipCapability` unannounced no daemon:191).
    Produtor NÃO vive (acp.PendingRequest sem tab/secret/vaultSkip; browser honest-empty).
    Bun anuncia por fallthrough — Go mantém unannounced até produtor. Lane = gate de anúncio.
  - `remote-chat-content-v1`: rotas POST `/v1/host/remote-chat-content` (read, {enabled})
    e `/v1/admin/host/remote-chat-content/update` (admin, {enabled}-> {enabled});
    gate Bun: sem store ou sem claim => 400 remoteChatContentUnsupported; enabled não-bool
    => 400 remoteChatContentRequired. Bun headless NÃO passa o store (gated-off).
    Store Bun: preference file {version:1,enabled}, default true, onChange -> evento
    {type:"remote-chat-content",serverId,enabled} p/ peers que claimaram a capability.
  - Textos i18n exatos confirmados em error/team.ts:237-239.
- (design) `WithBrowserTailCapabilities(BrowserTailOptions)`: SecretVault seam (substitui
  handler do respond-and-save só se presente), VaultSkipProducer (gate bool), RemoteChatContent
  store (rotas sempre registradas c/ 400 honesto sem store; anuncia só com store).
  Store concreto file-backed `{version:1,enabled}` default true + OnChange + event builder.
- (código) `browser_tail_store.go` + `browser_tail_caps.go` escritos; `go build`+`go vet`
  focados: EXIT=0. Escrevendo testes herméticos.
- (testes) `browser_tail_test.go`: 9 testes. No worktree estavam quebrados arquivos de
  lanes vizinhas em voo (`misc_admin_routes.go` containsString, `crm_email_test.go` itoa,
  `email_imap_test.go`, `channel_tail_*`) — prova inicial em cópia isolada tracked+
  browser_tail em /tmp (9/9 PASS lá); depois as lanes corrigiram e o teste rodou verde
  NO worktree (comando abaixo). Sem tocar arquivo alheio.

## Final

### Arquivos criados
- `go/internal/teamapi/browser_tail_caps.go` — `WithBrowserTailCapabilities(BrowserTailOptions)`:
  seam do respond-and-save (troca o handler do `browser_empty` só com seam viva; gates
  handoff→vault, submit forçado, sucesso `200 {}`, inativo `409`, falha mascarada `500`),
  gate do marker vault-skip, rotas remote-chat-content (read/update admin) com 400 honesto
  sem store; anuncia só com produtor injetado (typed-nil não anuncia).
- `go/internal/teamapi/browser_tail_store.go` — store da preferência remote-chat-content:
  arquivo `{version:1,enabled}` default `true` (nome Bun `openbot-remote-chat-content-v1.json`),
  zero-value usável/memory-only, `OnChange` só em flip, builder do evento
  `{type:"remote-chat-content",serverId,enabled}` com validação do contrato.
- `go/internal/teamapi/browser_tail_test.go` — 9 testes herméticos (fakes, TempDir, sem rede).

### Implementado vs bloqueado
- `remote-chat-content-v1`: COMPLETO (rotas + store + evento builder). Anuncia com store.
- `browser-secret-vault-v1`: rota real sobre seam injetável + gate de anúncio. BLOQUEADO no
  produtor: não existe registry de pending browser-secret no Go (browser host recusa
  beginTakeover/prepareSecret) — sem seam, comportamento atual (409 inativo, não anunciada)
  fica intacto. Ativação: lane browser/attention implementar `BrowserTailSecretVaultSeam`
  (resolver pending por requestId+agentId; no submit password salvar via
  `SaveVaultTypedLoginForMember`) e o coordenador injetar.
- `browser-vault-skip-v1`: projeção já existia (`vault_skip_browsing.go`); lane entrega o gate:
  anuncia só com `BrowserTailVaultSkipProducer.HasBrowserVaultSkipProducer()==true`.
  BLOQUEADO no produtor (nenhum hold emite vaultSkip hoje — ver nota de ativação lá).

### Linhas do coordenador (daemon.go)
Âncora atual: `go/internal/daemon/daemon.go:727` — `d.router.WithBrowserEmpty()`
(`DeclareBrowserVaultSkipCapability` em :191 fica como está; o attach também assegura o def).
Antes:
```go
	d.router.WithBrowserEmpty()
```
Depois:
```go
	d.router.WithBrowserEmpty()
	// Browser tail (L6): remote-chat-content announces with its
	// preference store; the secret-vault seam and vault-skip
	// producer stay off until the pending-secret/takeover
	// registry lands (then pass SecretVault/VaultSkipProducer).
	browserTailStore := teamapi.NewBrowserTailRemoteChatContentStore(
		filepath.Join(d.userData, "openbot-remote-chat-content-v1.json"))
	browserTailStore.OnChange(d.emitRemoteChatContent)
	if announced := d.router.WithBrowserTailCapabilities(teamapi.BrowserTailOptions{
		RemoteChatContent: browserTailStore,
	}); len(announced) > 0 {
		d.logf("daemon: browser tail capabilities announced: %v", announced)
	}
```
(`path/filepath` já importado em daemon.go:28.) Falta o método no daemon (arquivo do
coordenador, padrão `emitVaultChanged` em `daemon/vault_changed_events.go`), ex.:
```go
func (d *Daemon) emitRemoteChatContent(enabled bool) {
	event, err := teamapi.BrowserTailRemoteChatContentEvent(<host serverId>, enabled)
	if err != nil || d.remoteGlue == nil { return }
	d.remoteGlue.EmitMap(event)
}
```
Nota: Bun só envia a quem claimou `remote-chat-content-v1`; se o glue não filtra por claim,
coordenador decide (broadcast = app recebe evento de capability não anunciada na conexão).

### Testes executados (worktree, PC)
```
cd go && gofmt -w internal/teamapi/browser_tail_caps.go internal/teamapi/browser_tail_store.go internal/teamapi/browser_tail_test.go
GOMAXPROCS=4 go build ./internal/teamapi/   # ok
GOMAXPROCS=4 go vet ./internal/teamapi/     # limpo
GOMAXPROCS=4 go test ./internal/teamapi/ -run 'TestBrowserTail|TestBrowserEmpty|TestRestoreBrowserVaultSkip' -count=1
ok  github.com/.../internal/teamapi 0.033s   (9 browser_tail + 12 browser_empty + 3 vault_skip, todos PASS)
```

### Anunciadas / não anunciadas
- `remote-chat-content-v1`: ANUNCIA com o store do coordenador (produtor real: arquivo de preferência).
- `browser-secret-vault-v1`: NÃO anuncia — sem seam injetada (sem produtor). Inventário segue PARTIAL.
- `browser-vault-skip-v1`: NÃO anuncia — sem produtor de takeover com vaultSkip. Inventário segue MISSING.

### Rascunho p/ docs/go-migration-prompt.md (Progresso)
> `browser_tail` (L6): `remote-chat-content-v1` fechado com produtor real — rotas read/update
> + store da preferência `{version:1,enabled}` (default true) + builder do evento
> `remote-chat-content` (`teamapi/browser_tail_store.go`, `browser_tail_caps.go`); anuncia com
> o store injetado pelo daemon. `browser-secret-vault-v1` ganhou a rota real sobre seam
> injetável (`BrowserTailSecretVaultSeam`: gates, submit forçado, `200 {}`, inativo `409`),
> sem anúncio até a lane browser/attention dar o registry de pending-secret.
> `browser-vault-skip-v1` idem: gate `BrowserTailVaultSkipProducer` pronto, sem anúncio até
> haver hold de takeover emitindo `vaultSkip`. 9 testes herméticos verdes na package.

### Riscos / divergências honestas
- Update remote-chat c/ `Admin=true`: peer remoto não-admin toma 403 do dispatcher antes do
  gate do handler (Bun: claim/corpo antes do requireAdmin) — precedente do dispatcher Go.
- Cap-gate com lista nil pula a checagem (adaptação Go-frame do browser_empty; socket local).
- Store: arquivo não-v1/corrompido lê default e próximo Set substitui (Bun preserva versão
  mais nova intacta).
- Erro de seam/store vira 500 mascarado genérico (nunca vaza segredo/texto do seam).
- Attach não-desanuncia: chamar 2× com produtor menor mantém anúncio anterior (startup-once).
