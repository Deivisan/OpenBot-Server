---
lane: whatsapp_status
status: done
model: Muse Ember 1.1 Free
session: ses_da41ce668ffcVt2dpSwofLMDah
host: pc
updated: 2026-12-09T14:42:05-03:00
---

# whatsapp_status — whatsapp-status-reactions-v1 + whatsapp-working-message-v1

## Início
- Host declarado PC (worktree PC, nproc 16); thermal dir presente como em PC comum — seguirei instrução da lane: build/test focado.
- Lendo: AGENTS.md, inventário §L6 (connectors), contratos fork @5221b9a, Bun handlers, Go existente (whatsapp_caps/engine/wiring, connect).
- Objetivo: 4 rotas `/v1/admin/connectors/whatsapp/{status-reactions,status-reactions/update,working-message,working-message/update}`, arquivos novos `go/internal/connectors/whatsapp_status_*` apenas, store injetável, shape exato, 400 honesto, defaults Bun, sem segredo em log, expor `WithWhatsAppStatus(...)`, sem anunciar sem consumidor real (engine postar status/reação).

## Evidência (fork @5221b9a + Go existente)
- Contratos: `setting={workspaceId: identifier(1..128 UTF-16), flag: boolean estrito}`; list `empty -> {numbers: list(setting,32)}`; update `setting -> {}` (`whatsapp-status-reactions-v1.ts:10-15`, `whatsapp-working-message-v1.ts:10-15`).
- Bun rotas (`route-whatsapp-*.ts:15-41`): POST, `requireAdmin`, list ignora corpo e mapeia `whatsappOverview().accounts` com `flag !== false`; update parseia canônico -> service -> `{}`.
- Bun persistência (`whatsapp-connect.ts:294-314,359-360,422-441`; `whatsapp-driver.ts:96-104`): chaves `workingMessage`/`statusReactions` = `"1"/"0"` no registro selado de credenciais; padrão **true** (`!== "0"`, ausente=true); setter preserva demais valores e falha `whatsappNotConnected` sem registro; relink preserva só `"0"` anterior.
- Bun consumidores: `postsStatus` (working && !grupo) e gate em `messaging-service.ts:658` (statusReactions=false => não reage).
- Go hoje: engine já preserva `"0"` no selo (`whatsapp_engine.go:545-550,1127-1131`) mas **não tem getter/setter**; ingress **reage sem gate** (`whatsapp_ingress.go:298-331`, header: "No working status post") — ou seja, reaction producer existe sem gate (gate = 1 linha do coordenador usando helper desta lane); working-message **sem produtor** de status post.
- Decisão: prefs vivem no `MessagingCredentialStore` selado existente (store injetável; testes com file store em `t.TempDir()`), espelhando Bun; sem arquivo novo paralelo que divergiria do selo/`credentialValues`.
- Anúncio: **não anunciar** — status-reactions só após gate no ingress; working-message só após produtor de status post. Rotas servem shapes honestos mesmo com engine nil (lista vazia / update 404, convenção `whatsapp_caps`).

## Arquivos criados
- `go/internal/connectors/whatsapp_status_prefs.go` — prefs no registro selado (keys Bun), getter/setters do engine + forwarding do adapter, helpers de gate (`whatsappStatusReactionsEnabled`, `whatsappPostsStatus`), consts de capability (labels inertes).
- `go/internal/connectors/whatsapp_status_routes.go` — 4 handlers contrato-fiéis (lista `empty->{numbers}`, update canônico `->{}`), `WhatsAppStatusRoutes(adapter)` e `(*Service).WithWhatsAppStatus()`.
- `go/internal/connectors/whatsapp_status_prefs_test.go` — 10 testes herméticos (fake engine/transporte existentes + file store selado em `t.TempDir()`).

## Testes
- Cópia isolada em `/tmp/opencode/whatsapp-status-check` (cópia do módulo `go/` sem arquivos de lanes concorrentes quebrados — ver bloqueio abaixo): `go build`, `go vet` ok; `go test ./internal/connectors -run 'TestWhatsAppStatus' -count=1` **ok** (10 testes); vizinhos `TestWhatsAppCaps|TestWhatsAppWiring|TestWhatsAppStatus` **ok**.
- Worktree real: build/vet/test da package bloqueados por erro **alheio**: `go/internal/vault/pm_store.go:233,241: invalid map key type func(PasswordManagerStatus)` (lane de password-managers, untracked, em andamento). `discord_access.go` da outra lane também quebrava às 14:41 e foi corrigido por ela. Minha lane não edita arquivos alheios; repetir o comando focado no worktree assim que essas lanes assentarem.

## Linhas do coordenador (exatas)
1. **Rotas** — `go/internal/connectors/routes.go:61`: trocar
   `}, whatsappCapsExtraRoutes(svc.WhatsApp)...)` por
   `}, whatsappCapsExtraRoutes(svc.WhatsApp)..., WhatsAppStatusRoutes(svc.WhatsApp)...)`.
   (Alternativa equivalente: `svc.WithWhatsAppStatus()...`.)
2. **Gate de reactions (pré-condição p/ anunciar status-reactions)** — `go/internal/connectors/whatsapp_ingress.go`, em `receiveWhatsAppMessage`: após o `e.mu.Unlock()` (~linha 296) inserir `statusReactionsOn := e.whatsappStatusReactionsEnabled(ctx, workspaceID)`; e no topo do closure (~linha 298) inserir antes de `if session == nil`:
   ```go
   		if !statusReactionsOn {
   			return
   		}
   ```
3. **Manifesto teamapi (só ao anunciar)** — espelhar `WithWhatsAppExtraCapabilities` (`go/internal/teamapi/whatsapp_caps.go:91`): consts `whatsapp-status-reactions-v1`/`whatsapp-working-message-v1`, route refs das 4 rotas POST, attach anunciando cada uma só com consumidor real; tende a ficar `statusReactions=true` (após o item 2) e `workingMessage=false` até existir produtor de status post (consultar `e.whatsappPostsStatus(ctx, workspaceID, msg.IsGroup)`).
4. **Daemon** — logo após `go/internal/daemon/daemon.go:650-652` (bloco `WithWhatsAppExtraCapabilities`), chamar o attach do item 3 com os gates acima e logar como lá.

## Implementado vs bloqueado
- Implementado: leitura/escrita persistida das duas prefs no selo existente (default true, `"1"/"0"`, demais valores preservados), shapes exatos, 400 honesto (identifier vazio/>128 UTF-16 inclusive astral, bool estrito, corpo não-vazio na lista, JSON malformado), 404 workspace desconhecido, 500 falha de store, 400 unsupported sem credential store, nenhum segredo em log/erro.
- Bloqueado/fora desta lane: anúncio das duas capabilities (sem consumidor completo hoje — reactions sem gate no ingress; working sem produtor de status post), fiação nas linhas acima.

## Rascunho p/ `docs/go-migration-prompt.md` (Progresso)
- whatsapp_status: `whatsapp-status-reactions-v1` + `whatsapp-working-message-v1` implementadas em `connectors` (rotas+store selado+testes herméticos, sem anúncio). Pendente coordenador: append das rotas em `connectors/routes.go:61`, gate de reactions no ingress e manifesto teamapi condicionado a consumidor real.

## Riscos/divergências
- Lista com corpo não-vazio => 400 (codec pede `empty`); Bun ignora o corpo na rota — divergência deliberada na convenção `whatsapp_caps`, app honesto não é afetado.
- Lista não corta em 32 (decoder do contrato corta): paridade Bun (`map` sobre todas as contas); >32 contas quebraria o decode do cliente igual no Bun.
- Update exige conta linkada no engine (404); Bun exige registro+credenciais — equivalente prático no Go (conta só existe selada).
- Concorrência load-modify-save no selo tem o mesmo perfil dos setters existentes (`SetOwnNumber`); sem lock novo.
- Engine sem credential store: leitura=default true, escrita=400 unsupported (nunca flag volátil silenciosa).

