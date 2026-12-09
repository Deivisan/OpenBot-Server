---
lane: email_files
status: done
model: Muse Ember 1.1 Free (muse-ember-1.1-free)
session: unknown
host: pc
updated: 2026-12-09T00:00:00Z
---

# Lane email_files — início

- Host: PC por brief explícito (`nproc=16`, worktree
  `/home/deivi/Projetos/OpenBot-Server-worktrees/go`, branch `go`);
  `/sys/class/thermal` existe em x86_64 e não decide phone aqui (mesmo
  critério das lanes `email_imap`/`email_wire`/`email_attach`).
  Compilo/testo focado com `GOMAXPROCS=4`.
- Objetivo: destravar `email-files-v1` — REF/raw-body de
  `POST /v1/email/attachment` sobre o fetch IMAP existente
  (`EmailWireIMAPDialer`/`DownloadEmailIMAPAttachment`/
  `ResolveEmailIMAPAttachment`), servindo bytes/content-type via
  `result.file` do bridge binary (padrão `refAttachmentPreview` /
  `bridgeBinaryFileResult`), com caps, seam injetável e attach que
  liga `Files:true`/`FilesBridgeWired`.
- Lido: `AGENTS.md`; `docs/lanes/email_imap.md` (gate `FilesBridgeWired`,
  item 3 = REF do coordenador) e `email_attach.md` (`EmailIMAPWiring`
  gated, Files desligado sem certificação); fork `openbot-0850`
  @`5221b9a` (`email-v1.ts`: rota attachment `fileOnly`,
  `EMAIL_FILES_CAPABILITY="email-files-v1"`; `ipc-email.ts`:
  `isEmailAttachmentInput` `{accountId,ref,part}`, `fileBytes=100MiB`);
  Go: `email_imap_client.go` (seams + caps Bun),
  `email_imap_handlers.go` (`ResolveEmailIMAPAttachment`,
  `DecodeEmailIMAPAttachmentInput`, gates em
  `WithEmailIMAPCapabilities`), `email_attach_wiring.go`,
  `email_sync_attach.go` (passa `FilesBridgeWired` adiante),
  `email_wire_imap.go` (`DownloadPart` real),
  `remote/bridge_binary.go` + `rpc.go` (REF dispatch),
  `crm_email_wire_caps.go` (def `email-files-v1` + handler gate).
  Estado atual do daemon: `WithEmailSyncCapabilities` chamado SEM
  `FilesBridgeWired` (`daemon.go:220-228`) → files não anunciada.
- Skills: `golang-how-to`, `golang-security`, `golang-testing`.
- Não edito: `email_imap_*.go`, `email_wire_*.go`, `rpc.go`,
  `bridge_binary.go`, `daemon*.go`, `go.mod`, `bun/`, `rust/`.
  Só arquivos novos `email_files_*` em `internal/teamapi/` e
  `internal/remote/`. Fiação compartilhada = linhas do coordenador.

Plano:
1. `teamapi/email_files_ref.go` — caps exportados espelhando
   `EMAIL_LIMITS.fileBytes`, `ValidateEmailFilesFile` (size cap,
   missing vazio+sem-nome, sanitize nome/tipo p/ FileMeta),
   `ResolveEmailFilesAttachment` (= `ResolveEmailIMAPAttachment` +
   validate) e o seam `EmailFilesService` + adapter
   `EmailFilesResolver{Deps}`.
2. `teamapi/email_files_attach.go` — attach que certifica o REF:
   `NewEmailFilesWiring` (força `Files`+`FilesBridgeWired`),
   `Router.WithEmailFilesCapabilities` (força a flag),
   `EmailFilesServiceForDeps` / `EmailIMAPWiring.EmailFilesService`.
3. `remote/email_files_ref.go` — `refEmailAttachment` no Glue via
   registry por Glue (padrão `chat_wire`: compila sem editar a struct;
   coordenador só adiciona dispatch + `SetEmailFilesService`).
   Gates: peer autenticado 401 → claim `email-files-v1` 404 →
   serviço ligado senão 502 `server` → decode 400 → resolve
   (`*teamapi.Error` via `bridgeBinaryErrorResult`) → re-check de cap
   413 `too-large` → `bridgeBinaryFileResult` (inline/streamed).
4. Testes herméticos: fakes `fakeEmailIMAP*` em teamapi (fake session,
   TempDir, zero rede); em remote, fake service + fake session IMAP
   sobre `DownloadEmailIMAPAttachment`, glue de teste existente.
5. `gofmt` + build/vet/test focados; relatório final com linhas exatas
   do coordenador (`rpc.go` dispatch, `daemon.go` flag+`Set...`).

## Entrega (marco final)

Arquivos criados (só novos, prefixo único; nenhum existente tocado,
`go.mod` intocado — só stdlib):

- `go/internal/teamapi/email_files_ref.go` — núcleo do REF:
  `EmailFilesMaxBytes`/`EmailFilesFallbackType` (alias dos caps Bun,
  sem drift), `ValidateEmailFilesFile` (cap 413 `too-large` via
  `emailFilesSizeError`, vazio+sem-nome = `missing`, nome reduzido a
  um segmento sem controles e capado em UTF-16, tipo reduzido ao
  media type puro com fallback `application/octet-stream`),
  `ResolveEmailFilesAttachment` (= `ResolveEmailIMAPAttachment` +
  validate) e o seam `EmailFilesService` + adapter
  `EmailFilesResolver{Deps}`/`NewEmailFilesResolver`.
- `go/internal/teamapi/email_files_attach.go` — attach que liga o
  Files: `Router.WithEmailFilesCapabilities` (força
  `FilesBridgeWired` e delega), `NewEmailFilesWiring` (força
  `Files`+`FilesBridgeWired` em `EmailIMAPWiringOptions`),
  `EmailFilesServiceForDeps` e `EmailIMAPWiring.EmailFilesService`
  (nil sem store/Dial/Access; typed-nil conta como ausente).
- `go/internal/remote/email_files_ref.go` — `refEmailAttachment` no
  Glue: gates 401 unauthenticated → 404 `not_found` sem claim
  `email-files-v1` → 502 `server` sem serviço → 400
  `invalid_request` no decode (`DecodeEmailIMAPAttachmentInput`) →
  resolve (`*teamapi.Error` via `bridgeBinaryErrorResult`) →
  re-check `EmailFilesMaxBytes` (413) → `bridgeBinaryFileResult`
  (inline/streamed, nome+content-type no meta). Seam via registry
  por Glue (`SetEmailFilesService`, padrão `chat_wire` — compila
  sem editar a struct) + predicado `EmailFilesIsDispatch`.
- `go/internal/teamapi/email_files_test.go` — herméticos sobre os
  fakes das lanes vizinhas (TempDir, fake session, zero rede).
- `go/internal/remote/email_files_ref_test.go` — gates, streamed/
  inline, round-trip sobre fake `EmailIMAPSession` via
  `DownloadEmailIMAPAttachment` real, oversize 413.
- Este relatório.

Implementado × bloqueado:

| item | estado |
|---|---|
| REF/raw-body (`result.file`) sobre `ResolveEmailIMAPAttachment`/`DownloadEmailIMAPAttachment` | **implementado**, testado com fake session/serviço |
| caps (100 MiB, expected-size já no download, empty-missing) + sanitize nome/tipo | **implementado** (download + `ValidateEmailFilesFile` + re-check no REF) |
| seam injetável (`EmailFilesService`) + fiação no Glue (`SetEmailFilesService`) | **implementado** (registry; sem tocar `remote.go`) |
| attach `Files:true`/`FilesBridgeWired` | **implementado** (`WithEmailFilesCapabilities`/`NewEmailFilesWiring`) |
| anúncio de `email-files-v1` no daemon | **NÃO anunciado por esta lane** — exige as linhas do coordenador abaixo na mesma leva (dispatch no `rpc.go` + flag no daemon + `SetEmailFilesService`); sem dispatch, anunciar serviria o fallback JSON base64 que o codec `fileOnly` do app rejeita |
| produtor IMAP real | já existe (`EmailWireIMAPDialer.DownloadPart`, lane `email_wire`) — nada fabricado aqui; segredo segue verbatim do store Go (postura de `email_attach`, cipher é outra lane) |

## Linhas do coordenador (exatas)

Âncoras conferidas no HEAD atual. As três edições + o dispatch são
**uma leva só**: a flag sem dispatch anuncia com transporte errado,
e o dispatch sem serviço responde 502 honesto.

1. `go/internal/remote/rpc.go`, `dispatch`: após a linha 166 (`}` do
   bloco POST instance-transfer) e antes do comentário da linha 167
   (`// REF: sidebar-folders ...`) — inserir:
   ```go
   	// REF: email attachment raw body (email-files-v1):
   	// the codec is fileOnly, so the bytes ride
   	// result.file ahead of the Router's JSON fallback.
   	if EmailFilesIsDispatch(method, path) {
   		return g.refEmailAttachment(peerID, peer, body)
   	}
   ```
2. `go/internal/daemon/daemon.go`, bloco CRM/email:
   a. antes da linha 203 (`if crmStore, cerr := ...`), declarar a
      variável que atravessa o escopo do `else`:
      ```go
   	var emailFilesSvc teamapi.EmailFilesService
   ```
   b. no literal `WithEmailSyncCapabilities` (linhas 220–229), após
      a linha 228 (`OnEmailChanged: d.emitEmailChanged,`), adicionar:
      ```go
   			FilesBridgeWired: true,
   ```
   c. ainda no `else`, após a linha 235 (`}` do `if len(announced) > 0`)
      e antes do `}` da linha 236 que fecha o `else`, atribuir:
      ```go
   		emailFilesSvc = teamapi.EmailFilesServiceForDeps(teamapi.EmailIMAPDeps{
   			Email:  emailStore,
   			Dial:   emailDial,
   			Access: emailAccess,
   		})
   ```
3. `go/internal/daemon/daemon.go`, sítio do glue, após a linha 1044
   (`d.remoteGlue.SetInstanceBinary(...)`) — inserir:
   ```go
   			if emailFilesSvc != nil {
   				d.remoteGlue.SetEmailFilesService(emailFilesSvc)
   			}
   ```
   Esperado no log: `email-files-v1` junto às demais strings do
   `WithEmailSyncCapabilities`. **Não** chamar
   `WithEmailFilesCapabilities` além do attach de sync — dois
   attaches embrulhariam os handlers de novo (delegação correta,
   não idempotente); a flag no literal é o caminho mínimo. Se o
   coordenador preferir o attach dedicado em vez do sync attach,
   `WithEmailFilesCapabilities(deps)`/`NewEmailFilesWiring` já
   forçam a certificação — mas é um caminho OU outro.
4. Nada mais: sem campo novo no Glue (registry), sem `go.mod`.

## Testes executados

```sh
cd go
gofmt -w internal/teamapi/email_files_*.go internal/remote/email_files_*.go  # OK
GOMAXPROCS=4 go build ./internal/remote ./internal/teamapi                  # OK
GOMAXPROCS=4 go vet ./internal/remote ./internal/teamapi                    # OK
GOMAXPROCS=4 go test ./internal/teamapi -run 'TestEmailFiles' -count=1 -v
# PASS ResolveOverFakeSession / ValidateAndCaps (8 subcasos) /
#      AttachAnnounces / WiringForcesFlags — ok 0.009s
GOMAXPROCS=4 go test ./internal/remote -run 'TestEmailFiles' -count=1 -v
# PASS DispatchPredicate / RefGates (5 subcasos) /
#      RefStreamedAndInline / RefOverFakeSession / RefOversizeRefused — ok 0.027s
GOMAXPROCS=4 go test ./internal/teamapi -run 'TestEmailFiles|TestEmailIMAP|TestEmailWire|TestEmailIMAPWiring' -count=1  # ok 0.309s
GOMAXPROCS=4 go test ./internal/remote -run 'TestEmailFiles|TestBridgeBinary' -count=1                                  # ok 0.013s
GOMAXPROCS=4 go test ./internal/remote -race -run 'TestEmailFiles' -count=1                                             # ok 1.040s
```

Cobertura: resolve real sobre fake session (nome/tipo/bytes,
sessão fechada, part e access registrados), ghost 404 sem dial,
disabled `missing`, resolver nil = `server`; caps (fronteira sem
alocar + sanitize de nome/tipo, fallbacks, vazio nomeado vs
`missing`); attach (anuncia com Dial+Access, não anuncia sem Dial,
router nil seguro, wiring força flags, nil-store/typed-nil = nil);
REF (401 sem peer, 404 sem claim, 502 sem serviço e após unwire,
400 em 4 corpos ruins sem chamar o produtor, erro do produtor
passada adiante, streamed com `after` coletando os bytes no
fakeBridge, inline decodificável, round-trip com sanitize
`../photo.jpg`→`photo.jpg`, oversize 413 sem meta).

## Rascunho para docs/go-migration-prompt.md (Progresso)

- Lane `email_files`: REF raw-body de `POST /v1/email/attachment`
  (`remote/email_files_ref.go`, `refEmailAttachment` via seam
  `EmailFilesService`/registry por Glue) sobre
  `teamapi.ResolveEmailFilesAttachment` (fetch IMAP existente +
  validate/caps/sanitize em `email_files_ref.go`), com attach que
  força `FilesBridgeWired` (`WithEmailFilesCapabilities`/
  `NewEmailFilesWiring`). Testes herméticos focados verdes
  (teamapi+remote, -race ok). `email-files-v1` anuncia só quando o
  coordenador aplicar dispatch+flag+`SetEmailFilesService` na mesma
  leva — linhas exatas em `docs/lanes/email_files.md`.

## Riscos/divergências honestas

- Claim gate próprio do REF (sem claim = 404 `route not found`,
  padrão `chat_wire`): peer antigo que não negociou
  `email-files-v1` nunca recebe bytes crus — mas se o app chamar a
  rota sem claim esperando o fallback JSON, recebe 404 em vez do
  JSON. É o comportamento do codec `fileOnly` no Bun (o cliente só
  chama com a capability).
- O registry por Glue é o padrão `chat_wire` para não editar a
  struct; se o coordenador preferir campo no Glue (padrão
  `instance_binary`), o handler lê por `emailFilesSvc()` e a troca
  é mecânica — linhas no relatório cobrem só o registry.
- `ValidateEmailFilesFile` capa o nome em `emailLimitName` (200
  unidades UTF-16, mesmo cap dos nomes do wire de email) — nome de
  anexo mais longo que isso é truncado, não rejeitado. O Bun não
  capa o nome do anexo; divergência só cosmética no meta.
- Tipo do anexo: só token/token puro sobrevive; tipos com
  parâmetros ou espaços viram `application/octet-stream`. O parser
  IMAP real já devolve media type puro, então na prática isto só
  afeta seams defeituosos.
- O teste de oversize no REF aloca 100 MiB+1 uma vez (aceitável no
  PC; o boundary sem alocação está coberto em teamapi).
- Árvore compartilhada já estava suja no início da lane (lanes
  paralelas; ex.: `daemon.go` com `M` prévio e a linha `Model:` do
  suggest surgida durante a lane) — nenhum arquivo alheio foi
  tocado aqui; o gate completo do orquestrador confirma na árvore
  real.
