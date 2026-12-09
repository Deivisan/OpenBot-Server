---
lane: browser_secret
status: in_progress
model: Muse Ember 1.1 Free
session: unknown
host: pc
updated: 2026-12-09T00:00:00-03:00
---

# Lane browser_secret

Objetivo: destravar `browser-secret-vault-v1` implementando registry de pending-secret que a seam `BrowserTailSecretVaultSeam` espera. Arquivos novos prefixo `browser_secret_` em `go/internal/teamapi/` e/ou `internal/turns/`.

## Marco: início
- Host detectado: PC (nproc=16, hostname deivihome; /sys/class/thermal existe em desktop — falso positivo phone). Usuário confirmou PC. Compila/testa focado.
- Lendo AGENTS.md, inventário §browser, contratos fork `browser-secret-vault-v1.ts`/`browser-secret-v1.ts` @5221b9a, Go `browser_tail_caps.go`, `browser_empty.go`, `pending_inputs.go`, `internal/turns/uiblocks*.go`.

## Marco: leitura
- Contratos fork @5221b9a: `browser-secret-vault-v1.ts` (route respond-and-save, {requestId,agentId,secret≤4096}→empty), `browser-secret-v1.ts` (restore metadata), `ipc-browser-secret.ts` (BrowserSecretRequest método/origin/digits 4-12/requiresReload; parse response submit|/cancel|takeover), `ipc-approvals.ts` BrowserTakeoverRequest.
- Bun produtor `attention-registry.ts`: `#takeovers` por requestId; `respondToBrowserSecret` inativo se sem secret ou agent≠, `authSubmitting` se submitting, cancel→secret.cancel()+resolve cancel, takeover→cancela secret, limpa secret/vaultLogin/vaultSkip, requiresReload se submit falhou, beginTakeover+emit; submit→`secret.submit(secret, vaultLoginId!=undefined)`, se submitted e saveToVault&&method==password→`#saveTypedPassword` (vault.saveLogin origin/username/password), resolve complete; rota vault força decision=submit+saveToVault (route-agents.ts:391-393), gates handoff→vault (386-390).
- Go existente: seam `BrowserTailSecretVaultSeam`+handler 409/masked-500 em `browser_tail_caps.go` (não editar); honest-empty em `browser_empty.go`; saver real `SaveVaultTypedLoginForMember` em `vault_import_member_save.go`; projeção `BrowserSecretWire/WireBrowserTakeoverRequest` em `vault_skip_browsing.go`; daemon chama `WithBrowserTailCapabilities` só com RemoteChatContent (daemon.go:759-763), `d.vault` em daemon.go:92/912.

## Arquivos
(pendente)
