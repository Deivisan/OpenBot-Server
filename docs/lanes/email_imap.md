---
lane: email_imap
status: done
model: Muse Ember 1.1 Free
session: ses_da40953dcffeGO0P110E7g7ItD
host: pc
updated: 2026-12-09T18:40:00Z
---

# email_imap — início

Host: `nproc=16`, `/sys/class/thermal` presente (script ingênuo diria phone),
mas worktree PC + brief explícito `Host: PC` → tratar como PC, focado com
`GOMAXPROCS=4`, `go1.27.4`, `GOMODCACHE=/home/deivi/go/pkg/mod` (quente).

Objetivo: destravar as 5 side-strings sem produtor (`email-sync-v1`,
`email-domain-rules-v1`, `email-multi-account-v1`, `email-suggest-v1`,
`email-files-v1`) com seams IMAP/SMTP injetáveis + fakes, zero rede.
Só arquivos novos `email_imap_*` em `go/internal/teamapi/`. Não editar
`crm_email*.go`, `daemon*.go`, `go.mod`.

Auditoria rápida (fork @`5221b9a`, Go HEAD branch `go`):
- `crm_email.go WithCrmEmail`: suggest/attachment = rotas nil; overview.sync
  zero-only; add-account recusa `network`; apply `domain-rule-set` com pasta
  = deferral `auth` (remoção é escrita local real).
- `crm_email_wire_caps.go WithCrmEmailCapabilities` já declara as 6 defs e
  anuncia só com flag+handler (order já anunciável).
- Contratos: `email-v1.ts` (`EmailSyncEvent{type:"email-sync-changed",accounts}`,
  attachment `fileOnly`), `ipc-email.ts` (limits/errors/suggest shapes),
  Bun `email-service.ts` (testAccount=IMAP+SMP verify, syncStatus+syncChanged
  dedupe, ruleChange/domain-rule-set, suggest, attachment),
  `email-imap.ts/email-send.ts` (verifySmtp), `email-suggest.ts` (prompt/parse),
  `email-attachment.ts` (cap fileBytes), `route-email.ts` (raw file response).
- Skills: `golang-how-to`, `golang-testing`, `golang-security` (+database lida via how-to).

Plano (só arquivos novos, prefixo `email_imap_`):
1. `email_imap_client.go` — seams (Dialer/Session/SMTPVerifier/AccessResolver),
   `EmailIMAPError` por código, `VerifyAccount`, `DownloadAttachment` (caps Bun).
2. `email_imap_sync.go` — status tracker, dedupe, evento `email-sync-changed`.
3. `email_imap_suggest.go` — modelo seam, prompt/parse portados do Bun.
4. `email_imap_handlers.go` — wrappers que delegam aos handlers existentes
   (overview/add-account/apply) + suggest/attachment; `WithEmailIMAPCapabilities`
   anunciando só com produtor ligado+handler (files exige flag do canal raw do bridge).
5. `email_imap_test.go` — fakes herméticos (TempDir, zero rede).

Sem produtor real nesta lane: dialer IMAP real (stdlib não tem IMAP) e o
cipher de segredos são do coordenador; os anúncios ficam atrás dos seams/flags.

## Entrega (marco final)

Arquivos criados (só novos, prefixo único; nenhum existente tocado, `go.mod` intocado):

- `go/internal/teamapi/email_imap_client.go` — seams `EmailIMAPDialer`/
  `EmailIMAPSession`/`EmailSMTPVerifier`/`EmailIMAPAccessResolver`,
  `EmailIMAPError` (só código, nunca detalhe/segredo), mapeamento de erros,
  `VerifyEmailIMAPAccount` (= testAccount do Bun: IMAP→SMTP) e
  `DownloadEmailIMAPAttachment` com os caps de `email-attachment.ts`.
- `go/internal/teamapi/email_imap_sync.go` — `EmailIMAPSyncTracker`
  (progresso por conta, `Statuses`, `NotifySyncChanged` com dedupe por JSON
  como o `syncChanged` do Bun) e o evento `email-sync-changed` validado
  pelo guard (máx. `EMAIL_LIMITS.accounts`).
- `go/internal/teamapi/email_imap_suggest.go` — seam `EmailIMAPSuggestModel`,
  decode de `EmailSuggestInput` (rewrite/provider/model), prompt builder e
  parser de replies portados de `email-suggest.ts` (inert/quoted-strip/caps).
- `go/internal/teamapi/email_imap_handlers.go` — `EmailIMAPDeps`,
  `WithEmailIMAPCapabilities` (instala suggest/attachment substituindo os
  nil handlers e embrulha overview/add-account/apply delegando ao handler
  anterior), handlers de suggest/attachment/domain-rule-set/add-account
  verificado, `ResolveEmailIMAPAttachment` + `DecodeEmailIMAPAttachmentInput`
  prontos para o bridge binary REF.
- `go/internal/teamapi/email_imap_test.go` — 10 testes herméticos com fakes
  (zero rede, TempDir).

Anunciadas × não (condições em `WithEmailIMAPCapabilities`):

| string | anunciada quando | estado honesto hoje |
|---|---|---|
| `email-sync-v1` | `Sync` + `OnSyncChanged` ligados e overview embrulhado | NÃO (sem watcher/sync engine real) |
| `email-domain-rules-v1` | `Dial`+`Access` ligados e apply embrulhado | NÃO (sem dialer/cipher reais) |
| `email-multi-account-v1` | `Dial`+`SMTP` ligados e add-account embrulhado | NÃO (idem) |
| `email-suggest-v1` | `Dial`+`Model`+`Access` ligados e handler instalado | NÃO (sem modelo one-shot/dialer) |
| `email-files-v1` | `Dial`+`Access` + `FilesBridgeWired` (REF registrado) | NÃO (REF é do coordenador) |

Comportamento sem seams: zero deps = nada instalado/anunciado, deferrals
atuais intactos (teste `TestEmailIMAPCapabilitiesZeroDeps`).

## Linhas do coordenador (exatas)

Âncoras conferidas no HEAD atual da branch `go`.

1. `go/internal/daemon/daemon.go`, dentro do bloco CRM/email existente,
   após a linha 211 (`}` do `if announced := d.router.WithCrmEmailCapabilities...`)
   e antes do `}` da linha 212 — inserir (com os seams REAIS do item 4;
   **não chamar enquanto Dial/Access reais não existirem**):
   ```go
   		// IMAP-backed email side-projections (email_imap):
   		// cada string só anuncia com o produtor ligado.
   		if announced := d.router.WithEmailIMAPCapabilities(teamapi.EmailIMAPDeps{
   			Email:            emailStore,
   			Dial:             emailIMAPDialer,   // EmailIMAPDialer real (TLS, login, capabilities→savesSent)
   			SMTP:             emailSMTPVerifier, // EmailSMTPVerifier real (smtp verify)
   			Model:            emailSuggestModel, // adapter one-shot (TurnDriver generate)
   			Access:           emailAccessResolver, // abre o secret via cipher do host
   			Sync:             emailSyncTracker,  // *teamapi.EmailIMAPSyncTracker do watcher
   			Folders:          emailFolderCache,  // cache de pastas do sync
   			OnEmailChanged:   d.emitEmailChanged,
   			OnSyncChanged:    d.emitEmailSyncChanged,
   			FilesBridgeWired: true, // só após o REF do item 3
   		}); len(announced) > 0 {
   			d.logf("daemon: email imap capabilities announced: %v", announced)
   		}
   ```
2. `go/internal/daemon/events.go`, após `emitEmailTemplatesChanged`
   (linhas 220–226), adicionar:
   ```go
   func (d *Daemon) emitEmailSyncChanged(event teamapi.EmailIMAPSyncEvent) {
   	if d.remoteGlue != nil {
   		d.remoteGlue.EmitMap(map[string]any{"type": event.Type, "accounts": event.Accounts})
   		return
   	}
   	d.logf("daemon: email sync changed")
   }
   ```
   (o watcher chama `deps.NotifyEmailIMAPSyncChanged(tracker, accountIDs)` após `SetProgress`.)
3. Bridge binary REF do attachment (padrão `refAttachmentPreview`):
   - `go/internal/remote/bridge_binary.go`, após `refAttachmentPreview`
     (linha 177): novo `refEmailAttachment(peerID, peer, body)` —
     gate `bridgeBinaryAuthedPeer`, decode via
     `teamapi.DecodeEmailIMAPAttachmentInput(body)` (400 `invalid_request`),
     resolve via `teamapi.ResolveEmailIMAPAttachment(ctx, g.emailIMAP, input)`
     (erros `*teamapi.Error` via `bridgeBinaryErrorResult`), sucesso via
     `g.bridgeBinaryFileResult(peerID, peer, file.Name, file.Type, file.Bytes)`.
   - `go/internal/remote/remote.go:114` (`type Glue struct`): campo
     `emailIMAP teamapi.EmailIMAPDeps`; setar no daemon ao montar o glue
     (`daemon.go:885`, `remote.NewGlue(...)`) com os mesmos seams do item 1.
   - `go/internal/remote/rpc.go`, no switch da linha 155–166, adicionar:
     ```go
   	case teamapi.EmailAttachmentRoute:
   		return g.refEmailAttachment(peerID, peer, body)
     ```
4. **Bloqueado (sem produtor real nesta lane, nada fabricado):** dialer IMAP
   (stdlib não tem cliente IMAP; TLS/login/LIST/FETCH/DOWNLOAD do
   `EmailIMAPSession`), `VerifySMTP` real, cipher de segredos
   (`Access`: o `secret` gravado é cipher text opaco — usar como senha
   seria errado), adapter de modelo one-shot do suggest, watcher/sync
   engine que alimente o tracker. Cada um destrava sua string ligando o
   seam correspondente no item 1 — os handlers já estão instalados atrás deles.

## Testes executados

Worktree real (PC) — build verde; vet/test-build quebrados por arquivos de
outras lanes em voo (NÃO tocados por esta lane):

```sh
cd go
gofmt -w internal/teamapi/email_imap_*.go          # OK
GOMAXPROCS=4 go build ./internal/teamapi          # OK
GOMAXPROCS=4 go vet ./internal/teamapi            # FAIL alheio:
#   vet: internal/teamapi/crm_email_test.go:309:6: itoa redeclared in this block
#   internal/teamapi/workflow_producers_portable.go:172:6: other declaration of itoa
GOMAXPROCS=4 go test ./internal/teamapi -run TestEmailIMAP -count=1
#   FAIL [build failed] — mesmo `itoa` dup + announce_audit_test.go:234
#   unknown field Path in struct literal of type Route (ambos de outras lanes)
```

Cópia isolada em `/tmp/opencode/emailcheck` (só neutralizadas as quebras
alheias: removidos `misc_admin_*`/`workflow_producers_github*`, `containsString`
de volta em `acp_registry.go`, `itoa`→`itoaWP` em `workflow_producers_portable.go`):

```sh
GOMAXPROCS=4 go vet ./internal/teamapi            # OK
GOMAXPROCS=4 go test ./internal/teamapi -run 'TestEmailIMAP' -count=1 -v
# PASS TestEmailIMAPVerifyAccount / ErrorCodeMapping / DownloadCaps /
#      SyncTracker / SuggestParseAndPrompt / SuggestRoute /
#      AddAccountVerify / DomainRuleSet / SyncOverviewAndEvent /
#      FilesGateAndFallback / CapabilitiesZeroDeps
# ok github.com/Deivisan/OpenBot-Server/go/internal/teamapi 0.010s
GOMAXPROCS=4 go test ./internal/teamapi -run 'TestEmailIMAP|TestCrmEmailWire|TestCrmEmailAnnouncements|TestEmailLocalSurfaces|TestEmailAccountsLocalAndDeferred' -count=1
# ok ... 0.024s (vizinhos sem regressão)
```

Cobertura: verify (ordem IMAP→SMTP, savesSent, curto-circuitos), mapeamento
de códigos sem vazar texto, caps do attachment (expected-size, missing,
fallbacks), tracker (shape exata do wire, clamp, retryAt ISO, dedupe,
over-limit), suggest (prompt inert/quoted-strip, parse JSON/plain/garbage,
wanted=1 com instruction, rota 200/404/400), add-account verificado
(salva com savesSent / recusa auth sem salvar), domain-rule-set (set
persistido lowercase, não-selecionável→missing, remoção delega, ghost),
overview sync+folders do cache, gate do files (handler sem bridge flag
NÃO anuncia; com flag anuncia), zero-deps não anuncia nada.

## Rascunho para docs/go-migration-prompt.md (Progresso)

- Lane `email_imap`: seams IMAP/SMTP injetáveis + sync/suggest/attachment/
  domain-rules/multi-account prontos atrás deles em
  `go/internal/teamapi/email_imap_*.go` (`WithEmailIMAPCapabilities` anuncia
  as 5 strings só com o produtor ligado). Sem dialer/cipher/modelo/watcher
  reais nesta lane — ativação e REF do bridge nas linhas do coordenador em
  `docs/lanes/email_imap.md`. Nenhuma das 5 anunciada ainda.

## Riscos/divergências honestas

- Attachment: o handler do dispatcher devolve JSON
  `{name,type,bytes(base64)}` — fallback local; o shape do app é o file
  result do bridge REF (item 3). Por isso `email-files-v1` exige
  `FilesBridgeWired`; sem o REF ela nunca anuncia.
- `Provider` do suggest: valida só o padrão do ref; a regra "só provider
  conhecido vai ao modelo" do Bun fica no adapter do coordenador.
- Caps de texto do suggest fatiam por unidades UTF-16 como o JS
  (helper próprio), mas o prompt é montado sobre runes — igual ao Bun
  nos limites, sem garantia byte-a-byte em astrais raros.
- Overview embrulhado lê pastas do cache injetado; sem cache mantém
  `folders: []` (comportamento atual). Ícones de pasta vêm de
  `prefs.Icons` como no Bun.
- Attach é uma-vez-no-startup (padrão das lanes `*_caps`): re-anexar
  embrulha de novo (a delegação continua correta, mas não é idempotente
  quanto a instalação) e nunca revoga anúncio.
- Test-build do worktree quebrado por outras lanes (`itoa` duplicado,
  `announce_audit_test`); meus testes passaram na cópia isolada com
  essas quebras neutralizadas — o gate completo do coordenador é quem
  confirma na árvore real.

