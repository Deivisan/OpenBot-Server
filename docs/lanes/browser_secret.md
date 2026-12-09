---
lane: browser_secret
status: done
model: Muse Ember 1.1 Free
session: unknown
host: pc
updated: 2026-12-09T23:59:00-03:00
---

# Lane browser_secret

Objetivo: registry de pending-secret para destravar `browser-secret-vault-v1` como produtor real da seam `BrowserTailSecretVaultSeam`. Só arquivos novos `browser_secret_` em `go/internal/teamapi/`; nenhum arquivo existente editado por esta lane.

## Marco: leitura
- Contratos fork @5221b9a: `browser-secret-vault-v1.ts` (`/v1/browser-secrets/respond-and-save`, {requestId,agentId,secret≤4096}→{}), `browser-secret-v1.ts`, `ipc-browser-secret.ts` (BrowserSecretRequest: password|otp|authenticator, origin https, digits 4–12, requiresReload só true; dev decisions submit|cancel|takeover), `ipc-approvals.ts` BrowserTakeoverRequest.
- Bun `attention-registry.ts`: `#takeovers`; `respondToBrowserSecret` inativo sem secret/agent≠, `authSubmitting` se submitting; cancel→resolve cancel; takeover/submit-falho→cancela secret, limpa vaultLogin/vaultSkip, requiresReload se submit, `vaultNotSaved` se save+password, `beginTakeover`+emit (hold continua); submit submitted+saveToVault+password→`#saveTypedPassword` (falha de save só troca a nota); rota força decision=submit+saveToVault, gates handoff→vault.
- Go: seam+handler 409 em `browser_tail_caps.go`, honest-empty em `browser_empty.go`, saver `SaveVaultTypedLoginForMember`, projeção `BrowserSecretWire` em `vault_skip_browsing.go`. Não editados.

## Marco: implementação (arquivos)
- `go/internal/teamapi/browser_secret_registry.go` — `BrowserSecretRegistry` em memória: `Register` (valida contrato; Prepared obrigatório), `Claim` single-flight (`ErrBrowserSecretSubmitting`, `Release` idempotente), `Respond` submit|cancel|takeover espelhando Bun (submit→submitted resolve complete + salva só se password&&saveToVault; falha/outcome takeover→converte p/ takeover com requiresReload/vaultNotSaved; vault-fill em rotina→cancel vault-fill-failed; erro do saver degrada p/ nota not-saved, rota continua 200), `ResolveTakeover`, `Expire`/`ExpireDue` (lazy+sweep, TTL default 10min = USER_ANSWER_LIMIT_MS, sem goroutine), `Snapshot()` (wires p/ projeção), `RespondAndSaveBrowserSecret` = seam. Segredo digitado nunca entra em entry/resolution/evento/snapshot/erro; Prepared.Cancel exatamente 1× por transição terminal/conversão.
- `go/internal/teamapi/browser_secret_attach.go` — adapter `BrowserSecretVaultSaverFor(vault)`→`SaveVaultTypedLoginForMember`, `NewBrowserSecretRegistryWithVault`, gate `Router.WithBrowserSecretVaultRegistry(reg)` que anuncia só com registry não-nil E saver real.
- `go/internal/teamapi/browser_secret_test.go` — hermético (fakes, relógio falso, vault real em `t.TempDir()`, sem browser/rede): round-trip rota+vault selado, gates handoff→vault/submit-forçado/409, cancel/takeover, outcomes (otp não salva, vault-fill, saver-erro, sem-vault), Claim concorrente determinístico por canais, expiração, validação, nil/zero-value, limpeza de segredo (`%#v` sem sentinela), attach antes do tail-store.

## Marco: testes (PC, focado)
- `gofmt -w` nos 3 arquivos ✓
- `GOMAXPROCS=4 go build ./internal/teamapi ./internal/turns` ✓ (exit 0)
- `GOMAXPROCS=4 go vet ./internal/teamapi ./internal/turns` ✓ (exit 0)
- `GOMAXPROCS=4 go test ./internal/teamapi -run 'TestBrowserSecret' -count=1 -v` ✓ PASS (todos)
- `GOMAXPROCS=4 go test -race ./internal/teamapi -run 'TestBrowserSecret' -count=1` ✓ ok 1.037s
- `GOMAXPROCS=4 go test ./internal/teamapi -run 'TestBrowserTail|TestBrowserEmpty|TestBrowserSecret' -count=1` ✓ ok

## Anúncio
**Anunciada `browser-secret-vault-v1` somente com o registry ligado** via `WithBrowserSecretVaultRegistry` (registry não-nil + saver real; nil/sem-saver/vault-nil/typed-nil-saver ⇒ não anuncia e o 409 honest-empty fica). Sem produtor de entries no daemon ainda: quem chama `Register` é a lane do browser host (prepareSecret) — até lá o registry existe, a rota responde (409 sem entry) e a capability só liga com a fiação do coordenador abaixo. `browser-vault-skip-v1` NÃO anunciada nesta lane.

## Linhas do coordenador (daemon)
`go/internal/daemon/daemon.go` (estado conferido nesta sessão):
- Antes do bloco browser-tail (hoje linhas 750–763), construir o registry onde `d.vault` já está disponível (campo `d.vault`, init ~linha 912 em `New`), ex.: logo antes de `d.router.WithBrowserEmpty()` (linha 752):
  ```go
  browserSecretRegistry := teamapi.NewBrowserSecretRegistryWithVault(d.vault, teamapi.BrowserSecretRegistryOptions{
      BeginTakeover: /* browser host do lane de browser */, // opcional
      OnTakeover:    /* emit browser-takeover-requested */, // opcional
      OnResolved:    /* emit browser-takeover-resolved + snapshot */, // opcional
      RunsTurn:      /* routines.runsTurn */, // opcional
  })
  ```
- **Depois** de `d.router.WithBrowserEmpty()` (linha 752) e **antes** do `WithBrowserTailCapabilities` atual (linhas 759–763), OU passar `SecretVault: browserSecretRegistry` nessa mesma chamada (só quando `d.vault != nil`):
  ```go
  if announced := d.router.WithBrowserSecretVaultRegistry(browserSecretRegistry); len(announced) > 0 {
      d.logf("daemon: browser secret vault announced: %v", announced)
  }
  ```
  Ordem importa: helper antes do tail-call com store, senão o tail-call sem store reinstala o handler nil-store de remote-chat. Teste `TestBrowserSecretRegistryAttachBeforeBrowserTailStore` fixa essa ordem.
- Smoke esperado pelo coordenador: `POST /v1/browser-secrets/respond-and-save` com peer handoff+vault e entry registrada ⇒ 200 `{}` + login no vault; sem entry ⇒ 409; sem claim vault ⇒ 400 vaultUnsupported; sem claim handoff ⇒ 400 secureAuthUnsupported.
- Follow-up opcional (fora desta lane): trocar o handler de `/v1/browser-secrets/respond` (browser_empty) por `reg.Respond` e ligar `Register` no prepareSecret do browser host; aí sim entries reais nascem.

## Rascunho p/ docs/go-migration-prompt.md (Progresso)
- browser-secret-vault-v1: PARTIAL→producer pronto. Registry pending-secret em memória (`browser_secret_registry.go`+`browser_secret_attach.go`) implementa a seam `BrowserTailSecretVaultSeam` com semântica Bun (submit/cancel/takeover, vault-save só password, saver-erro degrada p/ nota, single-flight, expiração 10min lazy+sweep, limpeza de segredo). Capability anuncia só com registry+vault ligados (`WithBrowserSecretVaultRegistry`); fiação no daemon e produtor `Register` (browser host/prepareSecret) são do coordenador — até lá, sem entry real, a rota segue 409 honesta e `browser-vault-skip-v1` permanece não anunciada.

## Riscos/divergências honestas
- Expiração sem goroutine (lazy+`ExpireDue`): desvio do timer Bun; sem late-answer target ⇒ resolve cancel/expired.
- `Register` recusa requestId duplicado vivo (Bun `set` sobrescreveria); colisão UUID é desprezível e o erro é explícito.
- Metadado de secret exige origem https (`validBrowserSecretWire`/`isBrowserSecretRequest`): origens http do Bun (só vault-fill) ficam p/ lane do browser host.
- Username do typed-save vem de `BrowserSecretPendingInput.Username` (arg do submit_secret ou login escolhido — o produtor decide); `vaultCode`/2FA remoto não existe na rota e não foi modelado.
- Strings Go são imutáveis: segredo não é retido pelo registry, mas não há zeroing de memória prometido.
- Nota: o orquestrador commitou uma wave mid-session incluindo a 1ª versão destes arquivos; os edits finais (ordem de attach, nota vaultNotSaved em cancel, teste de ordem) ficaram como modificações não commitadas p/ o coordenador recolher.
