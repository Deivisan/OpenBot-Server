---
lane: email_sync
status: done
model: Muse Ember 1.1 Free
session: unknown
host: pc
updated: 2026-12-09T19:40:00Z
---

# email_sync — início

Host: brief `PC`; `nproc=16` confere (`/sys/class/thermal` existe em Linux
x86 — script ingênuo diria phone, como nas lanes irmãs). Worktree
`/home/deivi/Projetos/OpenBot-Server-worktrees/go`, branch `go`.
Compilo/testo focado com `GOMAXPROCS=4`.

Objetivo: produtor real de `email-sync-v1` — watcher/poller IMAP sobre as
seams `EmailIMAPDialer/Session` + `EmailIMAPAccessResolver` existentes,
status por conta (`loaded/total/retryAt`) no `EmailIMAPSyncTracker`,
evento `email-sync-changed` no shape do Bun (fork @`5221b9a`), com
cancelamento/timeouts da skill `golang-context`, goroutine única dona do
loop (`golang-concurrency`), testes herméticos com fakes
(`golang-testing`), segredo nunca em erro/log (`golang-security`).
Só arquivos novos `email_sync_*` em `go/internal/teamapi/`.

Leitura feita:
- `docs/lanes/email_imap.md` (sync=tracker+evento sem watcher;
  `WithEmailIMAPCapabilities` anuncia sync só com `Sync`+`OnSyncChanged`)
  e `email_wire.md` (dialer wire real sem IDLE; folder cache sem Put).
- Bun: `email-v1.ts` (`EmailSyncEvent`), `ipc-email.ts`
  (`EmailSyncStatus` com guard `loaded<=total`, retryAt timestamp|null),
  `email-service.ts` (`syncStatus`/`syncChanged` dedupe por JSON,
  `restartWatcher` só com enabled+acessos com senha),
  `email-sync.ts` (progresso de páginas no 1º passe; `kick` no mail),
  `email-watcher.ts` (IDLE + poll NOOP 2min, backoff 30s→5min),
  `email-throttle.ts` (cooldown 60s→15min dobrando, `passed`/`forget`).
- Go: `EmailIMAPSession` só tem `ListFolders/FetchThread/DownloadPart/Close`
  — **sem IDLE/NOOP/SEARCH**. Logo o watcher é **poller**: por ciclo,
  resolve+dial+`ListFolders` (o wire já faz LIST+STATUS por pasta).

Decisões (divergências honestas, documentadas no código):
1. Sem IDLE na seam ⇒ poll periódico (default 2min = `POLL_MS` do watcher
   Bun) em vez de push instantâneo; latência de detecção = intervalo.
2. `loaded/total` = soma dos `Total` (STATUS MESSAGES) das pastas
   selecionáveis do último poll OK — não há produtor de páginas de list
   no host Go (rota list segue deferral da lane crm_email), então o
   progresso por página do Bun não é replicável; o shape é idêntico e o
   valor muda quando chega/sai correio. Não se afirma "páginas carregadas".
3. Mudança de snapshot (pasta nova/total/unread) ⇒ `OnMail` (análogo ao
   `sync.kick` do Bun; sem páginas, o efeito real é o folder cache) +
   sink de pastas quando o cache expõe Put.
4. Falha de ciclo ⇒ throttle do Bun (60s→15min) virando `retryAt` +
   backoff 30s→5min por conta; sucesso zera backoff e limpa cooldown
   expirado (`passed`). Cancelamento do ctx-pai aborta sem registrar
   falha (shutdown não é erro de conta).
5. `Forget`/`ClearProgress` no tracker e `PutEmailSyncFolders` no
   `EmailWireFolderCache` nascem neste arquivo novo (mesmo package,
   nenhum arquivo existente editado).

Plano:
1. `email_sync_throttle.go` — throttle espelho de `email-throttle.ts`.
2. `email_sync_watcher.go` — watcher/poller, estado por conta, `Run`/`Kick`/
   `PollOnce`, notify dedupado, `WithEmailSyncCapabilities` (delega ao
   `WithEmailIMAPCapabilities` com tracker+emissor; anuncia só com
   Dial+Access+emissor+store).
3. `email_sync_watcher_test.go` — fakes herméticos (ciclo, poll/dedupe,
   erro→retryAt, cooldown skip, cancel, Run+Kick, attach anuncia/não).

Sem rede real, sem segredo real, sem `bun/`/`rust/`/`go.mod`.

## Entrega (marco final)

Arquivos criados (só novos, prefixo `email_sync_`; nenhum existente tocado —
`git status` mostra só `??` dos 4 arquivos abaixo, `go.mod` intocado):

- `go/internal/teamapi/email_sync_watcher.go` — `EmailSyncWatcher`
  (poller injetável: `Run` com ticker+Kick coalescido, `PollOnce`
  síncrono, ciclo resolve→dial→`ListFolders`→close com ctx-timeout de
  60s, snapshot path→total/unread, sink de pastas, `OnMail`/`OnState`,
  backoff 30s→5min, gate `Enabled`, forget de contas removidas) +
  `EmailSyncWatcherDeps/Options`, `EmailSyncFolderSink`,
  `EmailSyncAccountIDs(store)`, e os métodos same-package
  `EmailIMAPSyncTracker.Forget` e `EmailWireFolderCache.PutEmailSyncFolders`.
- `go/internal/teamapi/email_sync_throttle.go` — `EmailSyncThrottle`,
  espelho de `email-throttle.ts` (60s→15min dobrando, hit-em-cooldown
  no-op, `Passed` limpa expirado, `Forget`; callback fora do lock).
  `retryAt` do tracker é o `Until` dele.
- `go/internal/teamapi/email_sync_attach.go` — `EmailSyncDeps` +
  `(*Router).WithEmailSyncCapabilities`: monta watcher e delega ao
  `WithEmailIMAPCapabilities` (tracker como `Sync`, emissor como
  `OnSyncChanged`, cache como `Folders`+sink); sem Dial/Access/
  OnSyncChanged/Email devolve `(nil, nil)` e não instala nada.
- `go/internal/teamapi/email_sync_watcher_test.go` — 11 testes
  herméticos (fakes `emailSyncFakeDialer/Session`, relógio pinado,
  zero rede): throttle, ciclo+dedupe+shape JSON do evento,
  falha→retryAt→cooldown→dobro→recovery→falha fresca, gate de
  backoff vs `PollOnce`, gate disabled (clear 1×), cancel no meio do
  ciclo e pré-cancelado, `Run`+`Kick`+cancel, ticks do `Run`,
  falha de resolve, `Tracker.Forget`, attach (não anuncia sem
  emissor/dialer; anuncia `email-sync-v1` com a cadeia e o overview
  reflete loaded/total/pastas do cache alimentado pelo watcher).

Implementado × adiado/bloqueado:
- Implementado: produtor completo de `email-sync-v1` atrás das seams
  existentes (status por conta no tracker, evento dedupado no shape
  do Bun, retryAt do throttle, cancelamento/timeouts, attach).
- NÃO anunciado no daemon ainda: a fiação é do coordenador (abaixo);
  o attach só anuncia quando chamado com a cadeia completa E o
  coordenador sobe `Run` — anunciar sem o loop rodando seria
  capability sem produtor (o attach devolve o watcher justamente
  para o daemon ligá-lo ao `d.ctx`).
- Adiados documentados (sem produtor na seam, nada fabricado):
  IDLE push (sessão não tem IDLE/NOOP — detecção na próxima poll,
  default 2min); progresso por páginas do `email-sync.ts` (rota list
  segue deferral — `loaded/total` = soma dos STATUS das pastas
  selecionáveis; shape idêntico, semântica mais estreita);
  `applyRules`/MOVE de remetente do `email-watcher.ts` (sem
  SEARCH/FETCH-envelope/MOVE na sessão); throttle aplicado aos
  handlers de request (só o watcher consulta `Cooling` por ora);
  hint de throttle do servidor (erros são só código).

## Linhas do coordenador (exatas)

Âncoras conferidas no HEAD atual da branch `go` (turno desta lane).
Hoje o daemon **não** chama `WithEmailIMAPCapabilities` — o bloco
abaixo substitui o plano da lane `email_wire` por um attach só.

1. `go/internal/daemon/daemon.go`, struct `Daemon`, após a linha 98
   (`remoteGlue *remote.Glue`):
   ```go
   	// emailSyncWatcher polls IMAP accounts for email-sync-v1
   	// (nil until the email block below wires it).
   	emailSyncWatcher *teamapi.EmailSyncWatcher
   ```
2. `go/internal/daemon/daemon.go`, dentro do bloco CRM/email, após a
   linha 211 (`}` do bloco `WithCrmEmailCapabilities`) e antes do `}`
   da linha 212 — inserir:
   ```go
   		// IMAP/SMTP producers + sync watcher (email_wire +
   		// email_sync): ONE attach only — WithEmailSyncCapabilities
   		// delegates to WithEmailIMAPCapabilities with the tracker
   		// and emitter, announcing multi-account / domain-rules /
   		// sync only with the full chain linked.
   		emailDialer := teamapi.NewEmailWireIMAPDialer(teamapi.EmailWireOptions{})
   		emailAccess := teamapi.EmailWireAccessResolver{Store: emailStore}
   		folderCache := &teamapi.EmailWireFolderCache{Dial: emailDialer, Access: emailAccess}
   		if watcher, announced := d.router.WithEmailSyncCapabilities(teamapi.EmailSyncDeps{
   			Email:          emailStore,
   			Dial:           emailDialer,
   			SMTP:           teamapi.NewEmailWireSMTPVerifier(teamapi.EmailWireOptions{}),
   			Access:         emailAccess,
   			Folders:        folderCache,
   			OnSyncChanged:  d.emitEmailSyncChanged,
   			OnEmailChanged: d.emitEmailChanged,
   		}); watcher != nil {
   			d.emailSyncWatcher = watcher
   			d.logf("daemon: email capabilities announced: %v", announced)
   		}
   ```
   (`OnEmailChanged` também é o fallback de mail-changed do watcher
   quando `OnMailChanged` é nil — análogo ao `onChanged` do Bun.)
3. `go/internal/daemon/daemon.go`, logo após a linha 571
   (`d.ctx, d.cancel = context.WithCancel(context.Background())`):
   ```go
   	if d.emailSyncWatcher != nil {
   		go d.emailSyncWatcher.Run(d.ctx)
   	}
   ```
   (`Close()` já cancela `d.ctx` — nenhum stop adicional.)
4. `go/internal/daemon/events.go`, após `emitEmailTemplatesChanged`
   (linhas 220–226):
   ```go
   func (d *Daemon) emitEmailSyncChanged(event teamapi.EmailIMAPSyncEvent) {
   	if d.remoteGlue != nil {
   		d.remoteGlue.EmitMap(map[string]any{"type": event.Type, "accounts": event.Accounts})
   		return
   	}
   	d.logf("daemon: email sync changed")
   }
   ```

## Testes executados

Bug pego pelo meu próprio teste e corrigido na origem: o gate
disabled do `pollAll` dependia de `sawEnabled`, só marcado no
`pollAll` — via `PollOnce` o clear-on-disable nunca disparava.
Correção: `poll()` marca `sawEnabled` quando habilitado.

```sh
cd go
gofmt -w internal/teamapi/email_sync_*.go
GOMAXPROCS=4 go build ./internal/teamapi   # OK (exit 0)
GOMAXPROCS=4 go vet ./internal/teamapi     # OK (sem saída)
GOMAXPROCS=4 go test ./internal/teamapi -run TestEmailSync -count=1 -v
# --- PASS: TestEmailSyncThrottle
# --- PASS: TestEmailSyncWatcherPollCycleAndDedupe
# --- PASS: TestEmailSyncWatcherFailureRetryAndCooldown
# --- PASS: TestEmailSyncWatcherBackoffGateVsPollOnce
# --- PASS: TestEmailSyncWatcherDisabledGate
# --- PASS: TestEmailSyncWatcherCancel
# --- PASS: TestEmailSyncWatcherRunKickAndCancel
# --- PASS: TestEmailSyncWatcherRunTickPolls
# --- PASS: TestEmailSyncWatcherResolveFailure
# --- PASS: TestEmailSyncTrackerForget
# --- PASS: TestEmailSyncAttachAnnouncesOnlyWithWatcher
# PASS ok 0.054s
```

Verificação extra em cópia isolada `/tmp/opencode/email-sync-check`
(arquivos `email_sync_*` idênticos por `diff`; única neutralização na
cópia: `%v`→`set()` em `finished_attach_test.go:271`, quebra de outra
lane que derrubava o `vet`): `-race -run TestEmailSync` ok (1.09s) e
vizinhos `TestEmailSync|TestEmailIMAP|TestEmailWire|TestCrmEmailWire|
TestCrmEmailAnnouncements|TestEmailLocalSurfaces|
TestEmailAccountsLocalAndDeferred` ok (0.376s). Na árvore real o
build/vet/test voltaram a verde ao final da lane (churn de lanes
paralelas — `browser_view_caps.go`, `acp/context_session_registry.go`,
`workflow_attach_daemon.go` — quebrou e se arrumou durante a sessão;
nada disso foi tocado por esta lane).

## Rascunho para docs/go-migration-prompt.md (Progresso)

- Lane `email_sync`: poller IMAP real (`email_sync_watcher.go`:
  ciclo resolve→dial→LIST/STATUS→snapshot→tracker com o default de
  2min do watcher do Bun) + throttle espelho (`email_sync_throttle.go`)
  + attach único (`WithEmailSyncCapabilities`, delega ao
  `WithEmailIMAPCapabilities`) em `go/internal/teamapi/email_sync_*.go`.
  `email-sync-v1` anuncia quando o coordenador aplica as 4 linhas do
  relatório (struct+attach+`go Run(d.ctx)`+`emitEmailSyncChanged`) —
  sem ela nada muda (deferrals intactos). Divergências honestas vs
  Bun: sem IDLE (poll), `loaded/total` = soma de STATUS das pastas
  (sem produtor de páginas), sem applyRules/MOVE. Testes
  `TestEmailSync*` 11/11 verdes focados (-race ok).

## Riscos/divergências honestas

- `loaded/total` ≠ páginas carregadas do Bun: é a soma dos `Total`
  STATUS das pastas selecionáveis no último poll. Quando o produtor
  de páginas de list existir, a semântica deve migrar para ele (o
  tracker já aceita qualquer loaded/total do watcher).
- Latência de detecção de correio novo = intervalo de poll (2min
  default) vs instantâneo do IDLE. `Kick` permite acordar já.
- Serialização global dos ciclos (`pollMu`): N contas fazem fila
  atrás do ciclo mais lento (timeout de 60s cada). Bun usa conexões
  paralelas por conta; aqui a simplicidade venceu — observar no
  gate se o boot com muitas contas incomodar.
- Callbacks `On*` rodam dentro do ciclo (sob `pollMu`): não podem
  chamar `PollOnce` sincrono (documentado); o emissor do daemon só
  encaminha ao glue, como no contrato do tracker.
- Attach é uma-vez-no-startup (padrão das lanes `*_caps`): chamar
  junto do antigo bloco `WithEmailIMAPCapabilities` embrulha duas
  vezes (delegação correta, mas não idempotente) — as linhas do
  coordenador acima são de UM attach só.
- `EmailSyncAccountIDs` espelha o Bun (contas com secret), mas o
  store Go hoje guarda o segredo verbatim (divergência já registrada
  na lane `email_wire`); com cipher futuro, este é um dos pontos a
  revisitar.
