---
lane: email_attach
status: in_progress
model: Muse Ember 1.1 Free (muse-ember-1.1-free)
session: ses_da3fab0d1ffeHtNsAtMutIJNKa
host: pc
updated: 2026-12-09T18:17:16Z
---

# Lane email_attach — início

- Host: PC por brief explícito (`nproc=16`, worktree PC
  `/home/deivi/Projetos/OpenBot-Server-worktrees/go`, branch `go`);
  `/sys/class/thermal` existe em x86_64 e não decide phone aqui (mesmo
  critério das lanes `email_imap`/`email_wire`). Compilo/testo focado com
  `GOMAXPROCS=4`. `GOMODCACHE=/home/deivi/go/pkg/mod` quente.
- Objetivo: helper `EmailIMAPWiring` (arquivos novos `email_attach_*` em
  `go/internal/teamapi/`) que monta `Dial`/`SMTP`/`Access`/`FolderCache`
  reais sobre `EmailWireIMAPDialer`/`EmailWireSMTPVerifier`/
  `EmailWireAccessResolver`/`EmailWireFolderCache` e chama
  `WithEmailIMAPCapabilities` via `Attach`, com opt-ins honestos:
  `MultiAccount`/`DomainRules` só com Dial+SMTP / Dial+Access reais
  presentes nas deps; `Suggest`/`Files`/`Sync` desligados sem produtor
  (modelo, REF do bridge, watcher+tracker+emissor). Helper de evento
  `email-sync-changed` para o emissor do daemon (`events.go`).
- Não edito `email_imap_*.go`, `email_wire_*.go`, `crm_email*.go`,
  `daemon/*.go`, `go.mod`. Fiação = linhas do coordenador no relatório.
- Lido: `AGENTS.md`; `docs/lanes/email_imap.md` e `email_wire.md`
  (linhas do coordenador, gates por capability); `email_imap_client.go`
  (seams), `email_imap_handlers.go` (`EmailIMAPDeps`,
  `WithEmailIMAPCapabilities`: sync←Sync+OnSyncChanged+overview,
  domain←Dial+Access, multi←Dial+SMTP, suggest←Dial+Model+Access,
  files←Dial+Access+FilesBridgeWired), `email_imap_sync.go` (tracker,
  dedupe, `EmailIMAPSyncEventFor`), `email_wire_access.go`
  (resolver verbatim-supply + `EmailWireFolderCache.RefreshFolders`),
  construtores `NewEmailWireIMAPDialer/NewEmailWireSMTPVerifier`
  (`EmailWireOptions`), `daemon.go:202-212` (bloco CRM/email, âncora 211)
  e `events.go:220-226` (`emitEmailTemplatesChanged`).
  Padrão de wiring conferido em `feedback_wire_admin.go` /
  `skills_wire_attach.go` (`*Wiring` + `Attach(r) []string`, zero value safe).
- Skills: `golang-how-to`, `golang-testing`, `golang-security`,
  `golang-context` carregadas.

Plano:
1. `email_attach_wiring.go` — `EmailIMAPWiringOptions` (flags + overrides
   de seam p/ teste/coordenador + trio sync + certificação files),
   `NewEmailIMAPWiring(store, opts)`, `Attach`, `RefreshFolders`,
   `NotifyEmailSyncChanged`, `EmailIMAPSyncChangedWireMap`.
2. `email_attach_test.go` — hermético (fakes existentes
   `fakeEmailIMAP*`, `TempDir` via `emailIMAPFreshRouter`, zero rede):
   gating por flag/seam, round-trip add-account + domain-rule-set +
   folder-cache→overview, evento sync (dedupe + JSON do wire map).
3. `gofmt` + build/vet/test focados em `internal/teamapi`; relatório final
   com linhas exatas do coordenador (`daemon.go` pós-211, `events.go`).
