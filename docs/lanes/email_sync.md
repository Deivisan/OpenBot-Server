---
lane: email_sync
status: in_progress
model: Muse Ember 1.1 Free
session: unknown
host: pc
updated: 2026-12-09T19:00:00Z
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
