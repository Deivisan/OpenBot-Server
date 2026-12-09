---
lane: browser_secret_final
status: done
model: Muse Ember 1.1 Free
session: ses_da3e8ebe4ffe0J250tgE7B4Kwu
host: pc
updated: 2026-12-09T15:38:53-03:00
---

# Lane browser_secret_final

Objetivo: diagnosticar por que `browser-secret-vault-v1` segue MISSING no dump mesmo com `browser_secret` fiado, e fechar o produtor de pending-secret (seam injetável prepareSecret/takeover) + attach idempotente que anuncia só com registry+vault+produtor. Só arquivos novos `browser_secret_final_*` em `go/internal/teamapi/`; nenhum `browser_secret_*.go`/`browser_tail_*.go`/`daemon*.go` editado.

Host: `nproc=16` (script genérico diz "phone" por `/sys/class/thermal` existir; brief desta lane diz PC — seguido o brief, build/test focado no PC).

## Diagnóstico (com evidência)

**Causa 1 — bug de ordem no daemon (o MISSING do dump).** Em `go/internal/daemon/daemon.go`:
- linhas 828-830: `if d.vault != nil { browserTailOpts.SecretVault = teamapi.NewBrowserSecretRegistryWithVault(d.vault, ...) }`
- linhas 993-998 (~165 linhas depois): `if v, err := vault.New(userData); ... { d.vault = v; ... }` — **única** atribuição a `d.vault` no arquivo.

No gate da linha 828 `d.vault` é sempre nil ⇒ `SecretVault` nunca entra em `browserTailOpts` ⇒ `WithBrowserTailCapabilities` (linha 831) anuncia só `remote-chat-content-v1`, a def `browser-secret-vault-v1` fica declared-unannounced e o handler honest-empty (409) permanece. O dump é `daemon.New(...).Router().Capabilities()` (`go/cmd/openbot-go-hostd/main.go:114-127`), logo MISSING garantido — reproduzido hermeticamente em `TestBrowserSecretFinalDaemonOrderReproduction` (mesma ordem → 0 ocorrências da capability + 409; attach após o vault → exatamente 1).

**Causa 2 — nenhum produtor de entries.** Nenhum chamador de `BrowserSecretRegistry.Register` existia no host Go (grep: só testes). No fork Bun, a entry nasce no attention-registry quando chega um tool call `submit_secret`: requestId novo (`randomUUID()`), `BrowserHost.prepareSecret` prepara os campos na tab Electron real e devolve `PreparedBrowserSecret`, o hold é registrado e emitido como `browser-takeover-requested` (`src/backend/agent/attention-registry.ts:1894,1916-1935`; `src/backend/browser-host.ts:1823,438-446`). O Bun headless recusa `prepareSecret` (`packages/server-headless/src/headless-browser-host.ts:122-124`) e mesmo assim anuncia a capability só com `vault !== undefined` (`src/main/team-api-server.ts:3654`).

**Decisão desta lane (brief):** produtor real é impossível sem browser Electron/Chromium no Go hoje ⇒ seam injetável + bridge tool-call→`Register` + attach que anuncia **só** com registry+vault+produtor `Available()`. Com o produtor headless atual **não anuncia** (divergência deliberada vs Bun headless, documentada abaixo). O dump continuará MISSING até existir browser host em Go — agora pelo motivo certo, não pelo bug de ordem.

## Implementado vs bloqueado

Implementado (`go/internal/teamapi/browser_secret_final_producer.go`):
- `BrowserSecretFinalProducer` (seam): `Available() bool` + `PrepareSecret(ctx, BrowserSecretFinalToolCall) (BrowserSecretFinalPreparedSecret, error)` — o `prepareSecret` do browser host. `Arguments` é opaco (o produtor futuro parseia o `submit_secret`: tabId/method/targets/loginId, isolamento de tabs ligadas etc., como `parseBrowserToolCall` + `BrowserHost.prepareSecret` no Bun).
- `BrowserSecretFinalHeadlessProducer`: recusa como o `HeadlessBrowserHost` do Bun (`Available()=false`, `PrepareSecret` → `ErrBrowserSecretFinalProducerUnavailable`). É o único produtor real hoje; injetá-lo **não** anuncia.
- `BrowserSecretFinalProducerBridge`: `OnSubmitSecretToolCall(ctx, call)` — checa ctx/produtor, minta UUID se `RequestID` vazio (espelha Bun), roda `PrepareSecret` (erro do produtor descartado atrás de `ErrBrowserSecretFinalPrepareFailed`, sem vazar texto/segredo), exige Prepared vivo, e chama `Register` (metadado validado pelo registry; duplicado vivo recusado). Devolve o `BrowserSecretHandle` (o lado tool-call aguarda `Done()`). Nil-safe; `Available()`/`HasVaultSaver()`/`Snapshot()` expostos. Construtores `NewBrowserSecretFinalProducerBridge` e `NewBrowserSecretFinalBridgeWithVault`.
- `(*Router).WithBrowserSecretVaultFinal(bridge)`: attach idempotente. Anuncia **somente** com registry não-nil + `HasVaultSaver()` + produtor vivo (`browserTailPresent` + `Available()`); qualquer peça faltando (nil/typed-nil/sem-saver/headless) retorna nil, deixa o 409 honesto e nunca desanuncia. Repetir a chamada não duplica rota/def/capability (delega ao `WithBrowserSecretVaultRegistry`/`WithBrowserTailCapabilities`, que substituem in-place — provado em teste, inclusive após um tail-call posterior só com store).

Bloqueado/adiado (honesto):
- Browser host Go (Electron/Chromium, tabs, `prepareSecret` real que escreve nos campos da página): **inexistente** nesta árvore; sem ele nenhuma entry real nasce e a capability **não é anunciada no daemon** (ver linhas do coordenador: o attach com o produtor headless retorna nil de propósito).
- Emissão de `browser-takeover-requested`/snapshot para peers e hooks `BeginTakeover`/`OnTakeover`/`OnResolved`/`RunsTurn`: continuam do browser host/coordenador (o bridge expõe `Snapshot()`; os hooks entram por `BrowserSecretRegistryOptions`).
- Origens `http:` vault-fill só: `Register`/`validBrowserSecretWire` exige https (limitação herdada da lane `browser_secret`).

## Linhas do coordenador (daemon.go, conferidas nesta sessão)

Recomendado (menor diff): **não** tentar montar o registry no bloco do tail (linhas 827-833); montar depois que o vault existe.

1. Campo novo — após a linha 94 (`vault *vault.Vault`):
   ```go
   browserSecretBridge *teamapi.BrowserSecretFinalProducerBridge
   ```
2. Remover o gate prematuro — apagar as linhas 828-830 atuais:
   ```go
   if d.vault != nil {
       browserTailOpts.SecretVault = teamapi.NewBrowserSecretRegistryWithVault(d.vault, teamapi.BrowserSecretRegistryOptions{})
   }
   ```
   (e atualizar o comentário das linhas 821-823: o secret-vault agora é ligado após o vault, no item 3.)
3. Logo após o bloco do vault (após a linha 998, o `}` do `else` de `vault.New`), inserir:
   ```go
   // Browser-secret bridge: vault exists only now (the tail block
   // above ran with d.vault still nil). The headless producer
   // refuses prepareSecret, so this intentionally does NOT announce
   // browser-secret-vault-v1 until a real browser host producer
   // replaces BrowserSecretFinalHeadlessProducer. A nil vault
   // (vault.New failed) is safe: the attach gate stays closed.
   d.browserSecretBridge = teamapi.NewBrowserSecretFinalBridgeWithVault(d.vault,
       teamapi.BrowserSecretFinalHeadlessProducer, teamapi.BrowserSecretRegistryOptions{})
   if announced := d.router.WithBrowserSecretVaultFinal(d.browserSecretBridge); len(announced) > 0 {
       d.logf("daemon: browser secret vault announced: %v", announced)
   }
   ```
4. Quando o browser host Go existir (lane futura): trocar só o argumento produtor do item 3 pelo produtor real (com `Available()=true` quando houver tabs) e, no fluxo do tool call `submit_secret`, chamar:
   ```go
   handle, err := d.browserSecretBridge.OnSubmitSecretToolCall(ctx, teamapi.BrowserSecretFinalToolCall{
       AgentID: agentID, ThreadID: threadID, TurnID: turnID, TabID: tabID,
       Username: usernameArg, VaultLoginID: loginIDArg, Arguments: rawToolArgs,
   })
   // aguardar handle.Done() para resolver o tool call (espelho do pending.resolve do Bun)
   ```
   Nenhuma outra fiação é necessária: o mesmo attach passa a anunciar sozinho.
5. Smoke esperado **hoje** (com o item 3): dump continua sem `browser-secret-vault-v1` (esperado/honesto), rota segue 409 inactive, `remote-chat-content-v1` inalterada. Com produtor real: dump ganha a capability, tool call `submit_secret` registra a entry, `POST /v1/browser-secrets/respond-and-save` (peer handoff+vault) ⇒ 200 `{}` + login selado no vault.

Alternativa equivalente (não recomendada, diff maior): mover o bloco do vault (linhas 990-998) para antes de `WithBrowserEmpty()` (linha 820) e manter o gate da linha 828 — o item 3 continua necessário para o produtor.

## Testes (executados no PC, focado)

- `gofmt -w browser_secret_final_producer.go browser_secret_final_test.go` ✓
- `GOMAXPROCS=4 go build ./internal/teamapi` ✓ · `go vet ./internal/teamapi` ✓
- `GOMAXPROCS=4 go test ./internal/teamapi -run TestBrowserSecretFinal -count=1 -v` ✓ **PASS** (6 testes: reprodução da ordem do daemon, round-trip tool-call→Register→rota→vault selado em `t.TempDir()`, tabela de gates nil/typed-nil/sem-saver/headless, recusas do produtor — erro sem vazar segredo, wire http, ctx cancelado, duplicado, UUID mintado —, idempotência + ordem com tail posterior, nil-safety)
- `go test ./internal/teamapi -run 'TestBrowserSecret|TestBrowserTail|TestBrowserEmpty' -count=1` ✓ ok (sem regressão nas lanes vizinhas)
- `go test -race ./internal/teamapi -run TestBrowserSecretFinal -count=1` ✓ ok 1.068s

## Rascunho p/ docs/go-migration-prompt.md (Progresso)

- browser-secret-vault-v1: causa do MISSING no dump diagnosticada e produtor fechado como seam. O daemon montava o `SecretVault` antes de `vault.New` (`d.vault` sempre nil no gate) — capability nunca anunciava. Nova lane `browser_secret_final`: `browser_secret_final_producer.go` traz a seam `prepareSecret` (`BrowserSecretFinalProducer`), o bridge tool-call→`Register` (`OnSubmitSecretToolCall`, UUID mintado, erro do produtor sem vazamento) e o attach idempotente `WithBrowserSecretVaultFinal` que anuncia só com registry+vault+produtor vivo. Sem browser Electron em Go o produtor é o headless que recusa (`BrowserSecretFinalHeadlessProducer`) e a capability **não** anuncia — divergência deliberada vs Bun headless (que anuncia só com vault); o dump segue MISSING pelo motivo certo. Fiação no daemon (construir o bridge após o vault, linhas no relatório da lane) é do coordenador; quando um browser host real existir, basta injetá-lo.

## Riscos/divergências honestas

- vs Bun headless: Bun anuncia `browser-secret-vault-v1` só com vault presente, mesmo sem poder preparar segredo; aqui o gate exige produtor vivo (brief da lane) — no aparelho o app verá a capability ausente até haver browser host, em vez de anunciada-e-sempre-409.
- `Arguments` opaco: toda a validação de targets/isolamento de tabs do `prepareSecret` do Bun desktop fica para a lane do browser host; o bridge não fabrica produtor.
- `WithBrowserSecretVaultFinal` não desanuncia: chamar gated-off depois de um attach bem-sucedido mantém o anúncio (documentado; startup chama 1×).
- Registry sem goroutine de expiração (herdado): holds vencem lazy/`ExpireDue`.
