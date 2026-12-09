---
lane: email_attach
status: done
model: Muse Ember 1.1 Free (muse-ember-1.1-free)
session: ses_da3fab0d1ffeHtNsAtMutIJNKa
host: pc
updated: 2026-12-09T18:20:11Z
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

## Entrega (marco final)

Arquivos criados (só novos, prefixo único; nenhum existente tocado,
`go.mod` intocado — só stdlib `context`/`reflect`/`time`):

- `go/internal/teamapi/email_attach_wiring.go` —
  `EmailIMAPWiringOptions` + `NewEmailIMAPWiring(store, opts)` +
  `EmailIMAPWiring{Store, Deps, FolderCache, SyncTracker}`:
  monta os seams reais por padrão
  (`NewEmailIMAPWireIMAPDialer(Wire)` /
  `NewEmailWireSMTPVerifier(Wire)` /
  `EmailWireAccessResolver{Store}` /
  `EmailWireFolderCache{Dial, Access}`), aceita overrides
  explícitos por seam (testes/coordenador) e retém só nas
  `Deps` o que a flag correspondente linkou.
  `Attach(r)` = `WithEmailIMAPCapabilities(w.Deps)` (nil-router
  safe, padrão `FeedbackWiring`). `RefreshFolders` delega ao
  cache concreto (fail-closed `server` sem ele; ctx nil →
  Background). `NotifyEmailSyncChanged(ids)` delega ao
  `Deps.NotifyEmailIMAPSyncChanged` (dedupe do tracker;
  false enquanto o trio sync não linka).
  `EmailIMAPSyncChangedWireMap(event)` valida tipo +
  guard de contas (`EmailIMAPSyncEventFor`, nil→`[]`) e
  devolve `{"type":"email-sync-changed","accounts":[...]}`.
  Guarda anti typed-nil (`reflect`) em todos os seams
  interface: override `(*T)(nil)` conta como ausente e o
  produtor wire real é construído no lugar.
- `go/internal/teamapi/email_attach_test.go` — testes
  herméticos sobre os fakes das lanes vizinhas
  (`fakeEmailIMAP*`, `emailIMAPFreshRouter` em `TempDir`,
  zero rede): gating (13 subcasos + nil-store), round-trip
  de rotas (refresh→overview, add-account, domain-rule-set),
  round-trip do evento sync (notify+dedupe+JSON do wire
  map+recusas) e segurança typed-nil/zero-value.

Implementado × bloqueado:

| capability | wiring | estado |
|---|---|---|
| `email-multi-account-v1` | `MultiAccount:true` + Dial/SMTP reais nas deps | anuncia com a linha do coordenador 1 (produtor wire testado em `email_wire`) |
| `email-domain-rules-v1` | `DomainRules:true` + Dial/Access reais nas deps | idem (aceita a postura do resolver atual — ver riscos) |
| `email-sync-v1` | `Sync` só com tracker+emissor; helper de evento pronto | **NÃO anuncia**: sem watcher/IDLE alimentando `SetProgress`, tracker é store, não produtor |
| `email-suggest-v1` | `Suggest` só com `Model` suprido (helper nunca constrói modelo) | **NÃO anuncia**: sem adapter de modelo one-shot |
| `email-files-v1` | `Files` só com `FilesBridgeWired` certificado | **NÃO anuncia**: REF do bridge binary é do coordenador (item 3 do relatório `email_imap.md` segue válido) |

Nota de seams compartilhados (documentada no código e testada):
`Suggest`/`Files` levam Dial+Access reais às deps, que é
exatamente o produtor de domain-rules downstream — linkar
qualquer um dos dois anuncia domain-rules junto. Verdadeiro,
não vazamento: não há como rodar suggest/files via IMAP sem o
produtor de domain-rules estar igualmente vivo.
`FolderCache` (default on, `DisableFolderCache` opt-out)
alimenta o overview sem anunciar nada sozinho.

Esta lane em si **não anuncia nada no daemon** (nenhum
compartilhado editado); o anúncio multi/domain só acontece
quando o coordenador aplicar a linha 1 abaixo.

## Linhas do coordenador (exatas)

Âncoras conferidas no HEAD atual (`daemon.go:209-212`,
`events.go:220-228`).

1. `go/internal/daemon/daemon.go`, dentro do bloco CRM/email,
   após a linha 211 (`}` do `if announced := d.router.WithCrmEmailCapabilities...`)
   e antes do `}` da linha 212 — inserir:
   ```go
   		// IMAP/SMTP wire producers (email_attach sobre
   		// email_wire): multi-account e domain-rules
   		// anunciam com produtor real; sync/suggest/files
   		// seguem desligados (watcher/modelo/REF pendentes).
   		emailWiring := teamapi.NewEmailIMAPWiring(emailStore, teamapi.EmailIMAPWiringOptions{
   			MultiAccount:   true,
   			DomainRules:    true,
   			OnEmailChanged: d.emitEmailChanged,
   		})
   		if announced := emailWiring.Attach(d.router); len(announced) > 0 {
   			d.logf("daemon: email imap capabilities announced: %v", announced)
   		}
   ```
   Esperado no log: as duas strings multi-account/domain-rules.
   A variável é escopada ao bloco (o cache concreto segue vivo
   via `Deps.Folders` nos handlers; refresh só volta a ter
   chamador quando o watcher existir — aí o coordenador iça a
   wiring para fora do bloco no mesmo movimento).
2. `go/internal/daemon/events.go`, após `emitEmailTemplatesChanged`
   (linhas 220–226) e antes de `emitWorkflowsChanged` (linha 228) —
   adicionar (método não usado compila; pode pousar já, mas
   **não** passar `OnSyncChanged`/`Sync:true` na linha 1 até o
   watcher alimentar o tracker):
   ```go
   func (d *Daemon) emitEmailSyncChanged(event teamapi.EmailIMAPSyncEvent) {
   	if wireMap, ok := teamapi.EmailIMAPSyncChangedWireMap(event); ok && d.remoteGlue != nil {
   		d.remoteGlue.EmitMap(wireMap)
   		return
   	}
   	d.logf("daemon: email sync changed")
   }
   ```
   Ativação futura do sync (lane do watcher): `Sync:true`,
   `SyncTracker: tracker`, `OnSyncChanged: d.emitEmailSyncChanged`
   nas opções; watcher chama `tracker.SetProgress(...)` +
   `emailWiring.NotifyEmailSyncChanged(ids)` (+ `RefreshFolders`
   nos reconnects) — só então `email-sync-v1` anuncia.
3. Nada mais: sem `go.mod`, sem REF novo (files segue o item 3
   de `email_imap.md`), sem adapter de modelo (suggest).

## Testes executados

```sh
cd go
gofmt -w internal/teamapi/email_attach_wiring.go internal/teamapi/email_attach_test.go
GOMAXPROCS=4 go build ./internal/teamapi   # OK
GOMAXPROCS=4 go vet ./internal/teamapi     # OK
GOMAXPROCS=4 go test ./internal/teamapi -run 'TestEmailIMAPWiring' -count=1 -v
# PASS GatingFlags (13 subcasos: no-flags/multi/domain/both/
#      suggest±model/files±bridge/sync±tracker±emitter/
#      folder-disabled/nil-store) + RoundTripRoutes +
#      SyncEventRoundTrip + TypedNilSafety
# ok .../internal/teamapi 0.014s
GOMAXPROCS=4 go test ./internal/teamapi -run 'TestEmailIMAPWiring|TestEmailIMAP|TestEmailWire' -count=1
# ok 0.307s (vizinhos sem regressão)
GOMAXPROCS=4 go test ./internal/teamapi -race -run 'TestEmailIMAPWiring' -count=1
# ok 1.206s
```

Transiente durante a execução: a árvore compartilhada estava
em voo por lanes paralelas e duas rodadas intermediárias
falharam por quebras alheias (`agent_create_attach_test.go`
import não usado; `browser_view_caps.go` duplicado +
`email_sync_attach.go` sem `time`) — os autores corrigiram e
as três rodadas acima passaram limpas na árvore final.
Nenhum arquivo alheio foi tocado por esta lane; o gate
completo do orquestrador confirma na árvore real.

Cobertura: flag sem seam suprido não linka (suggest sem
modelo, files sem bridge, sync sem tracker/emissor);
produtor suprido sem flag é retido das deps (não só não
anunciado); nil-store zera tudo; round-trips reais de
refresh→overview (pasta Work do cache), add-account
verificado com savesSent + `OnEmailChanged`, domain-rule-set
persistido lowercase; evento sync com dedupe, JSON exato do
wire (`type`/`accountId`/`loaded`/`total`/`retryAt` ISO),
recusas mistyped/over-limit e `accounts:[]` (nunca null);
typed-nil cai para o produtor wire real por tipo
(`*EmailWireIMAPDialer` etc.); zero-value e router nil são
no-ops seguros.

## Rascunho para docs/go-migration-prompt.md (Progresso)

- Lane `email_attach`: `EmailIMAPWiring` (`email_attach_wiring.go`)
  monta Dial/SMTP/Access/FolderCache reais sobre os produtores
  `email_wire` e entrega `Deps` gated para
  `WithEmailIMAPCapabilities` — flags `MultiAccount`/
  `DomainRules` só linkam com os seams reais nas deps;
  `Suggest`/`Files`/`Sync` ficam desligados sem modelo/REF/
  watcher (helper de evento `email-sync-changed` pronto).
  Fiação de 1 bloco no daemon (linhas no relatório) anuncia
  `email-multi-account-v1` e `email-domain-rules-v1`;
  `email-sync-v1`/`email-suggest-v1`/`email-files-v1` seguem
  não anunciadas. Testes `TestEmailIMAPWiring*` verdes focados
  (gating+round-trips, -race ok).

## Riscos/divergências honestas

- `DomainRules` (e suggest/files se um dia linkarem) aceita a
  postura atual do `EmailWireAccessResolver`: segredo gravado
  verbatim no store Go volta como senha em memória (sem cipher
  do host ainda). É o único ponto a trocar quando o cipher
  pousar — override `Access` nas opções, zero mudança aqui.
- Override estrutural zero (`EmailWireAccessResolver{Store:nil}`
  como valor) conta como presente no gate (reflect só pega
  typed-nil de kinds ponteiro/etc.) mas resolve tudo como
  `missing` fail-closed — seams supridos são do chamador.
- FolderCache default-on instala o wrapper do overview com
  pastas vazias até alguém chamar `RefreshFolders` (watcher
  futuro); sem anúncio. `DisableFolderCache:true` retém tudo.
- `Attach` segue one-way como o downstream: chamar 2× embrulha
  de novo (delegação correta, não idempotente) e nunca revoga.
- Sync honesto ≠ sync pronto: tracker+emissor+`Notify` existem
  e são testados, mas sem watcher/IDLE o progresso é sempre
  zero — por isso `Sync` não entra na linha do coordenador.
