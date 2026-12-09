---
lane: email_wire
status: done
model: Muse Ember 1.1 Free (muse-ember-1.1-free)
session: ses_da4022c4bffdgnUo2PgCFbsxL0
host: pc
updated: 2026-12-09T15:13:46-03:00
---

# Lane email_wire — início

- Host detectado: PC (AMD Ryzen 7 5700G, 16 cores, deivihome). `/sys/class/thermal` existe em qualquer Linux x86_64 — brief da lane diz PC explicitamente, então compilo/testo focado na package.
- Objetivo: cliente IMAP/SMTP real mínimo (sem dep nova) atrás de `EmailIMAPDialer/Session`/`EmailSMTPVerifier` da lane `email_imap`, destravando `email-sync-v1`, `email-domain-rules-v1`, `email-multi-account-v1` (suggest/files ficam atrás de modelo/raw).
- Lendo: AGENTS.md (já injetado), `docs/lanes/email_imap.md`, `go/internal/teamapi/email_imap_*.go`, `crm_email*.go`, contratos no fork `/home/deivi/Projetos/openbot-0850` @5221b9a.
- Arquivos novos apenas, prefixo `email_wire_` em `go/internal/teamapi/`. Não edito compartilhados nem `go.mod`.

## Leitura (marco 1)

- `email_imap` (done): seams prontos. `EmailIMAPSession{ListFolders, FetchThread, DownloadPart, Close}`,
  `EmailIMAPDialer.DialIMAP(ctx, access) (session, savesSent, fail)`,
  `EmailSMTPVerifier.VerifySMTP(ctx, access)`. `WithEmailIMAPCapabilities` anuncia:
  sync ← Sync+OnSyncChanged; domain-rules ← Dial+Access; multi-account ← Dial+SMTP;
  suggest ← Dial+Model+Access; files ← Dial+Access+FilesBridgeWired.
- Bun @5221b9a: `email-imap.ts` CONNECT_TIMEOUT_MS=20_000, OPERATION_TIMEOUT_MS=60_000,
  tlsOptions minVersion TLSv1.2 + rejectUnauthorized=!isLoopbackHost(127.0.0.1/::1/localhost),
  secure=security==tls, doSTARTTLS=starttls. `verifySmtp` = nodemailer transport.verify()
  (EHLO/STARTTLS/Auth). `email-folders.ts`: role por INBOX/specialUse, parentOf por delimiter,
  selectable=!\\Noselect&&!\\NonExistent, name=último componente, caps folderPath/folderName/folders.
- Go store: `storedEmailAccount{Username,Imap/Smtp EmailServer{host,port,security∈{tls,starttls}},...}`,
  segredo persistido é cipher opaco (Access resolver é do coordenador — esta lane NÃO lê secret).
- Plano: `email_wire_imap.go` (greeting/CAPABILITY/STARTTLS/LOGIN(x-GM-EXT-1→savesSent)/LIST+STATUS/
  SELECT/FETCH whole-message p/ thread/ FETCH part p/ download, modified-UTF7 decode, ctx+deadline+
  AfterFunc fecha conn, nunca segredo em erro — só `EmailIMAPError.Code`), `email_wire_smtp.go`
  (net/smtp: implicit TLS ou STARTTLS-required + PLAIN/LOGIN auth, deadline por conn),
  `email_wire_test.go` (fake IMAP em net.Pipe, fake SMTP+IMAP TLS em loopback c/ cert self-signed,
  erro auth sem vazar senha). FetchThread: BODY.PEEK[] inteiro (cap) parseado via net/mail => headers+
  text/plain+nomes de anexo; DownloadPart: HEADER.FIELDS+part com decode base64/qp.

## Implementação (marco 2)

- `go/internal/teamapi/email_wire_imap.go` — `EmailWireIMAPDialer`/`emailWireIMAPSession`:
  greeting→CAPABILITY→STARTTLS-obrigatório→LOGIN→CAPABILITY (X-GM-EXT-1→savesSent),
  TLS implícito p/ security=tls, LIST+STATUS best-effort, SELECT+UID FETCH thread/download,
  reader com literais {n} e caps, modified-UTF7 encode/decode, mailbox/credenciais quoteados
  (CR/LF recusado), ctx via deadline+AfterFunc, erros só código.
- `go/internal/teamapi/email_wire_smtp.go` — `EmailWireSMTPVerifier` via net/smtp: dial com deadline
  antes do greeting, TLS implícito ou STARTTLS exigido, PLAIN>LOGIN (auth LOGIN próprio), recusa→auth.
- `GOMAXPROCS=4 go build ./internal/teamapi` OK após gofmt (sem deps novas, go.mod intocado).

## Entrega (marco final)

Arquivos criados (só novos, prefixo `email_wire_`; nenhum existente tocado):

- `go/internal/teamapi/email_wire_imap.go` — `EmailWireIMAPDialer` + sessão:
  greeting→CAPABILITY→STARTTLS (exigido; recusa `tls` sem a extensão)→LOGIN→CAPABILITY
  (`X-GM-EXT-1`→savesSent); TLS implícito p/ security=tls (TLS≥1.2, SNI, verify exceto
  loopback como o Bun); LIST+STATUS best-effort (roles/parent/name/selectable fiéis a
  `email-folders.ts`); SELECT+UID FETCH thread (BODY.PEEK[] via net/mail: headers,
  text/plain decodificado, anexos) e DownloadPart (HEADER.FIELDS+part, base64/qp);
  literais {n} com caps, modified-UTF7, quoted-string com guarda CR/LF, timeouts
  20s/60s/5s do Bun, ctx via deadline+`context.AfterFunc` fecha a conn.
- `go/internal/teamapi/email_wire_smtp.go` — `EmailWireSMTPVerifier` via `net/smtp`:
  deadline armado antes do greeting, TLS implícito ou STARTTLS exigido, AUTH PLAIN>LOGIN
  (LOGIN próprio), recusa vira `auth` sem o texto do servidor.
- `go/internal/teamapi/email_wire_access.go` — `EmailWireAccessResolver` (store atual guarda
  o segredo verbatim — divergência já documentada em `crm_email_store.go`; é o único ponto a
  trocar quando houver cipher) e `EmailWireFolderCache` (`RefreshFolders` disca 1× e cacheia;
  leitura nunca disca).
- `go/internal/teamapi/email_wire_test.go` — fakes herméticos (IMAP em `net.Pipe`, SMTP em
  loopback com cert efêmero; zero rede externa).

Implementado × bloqueado (evidência: fork @5221b9a `email-imap.ts`/`email-send.ts`/
`email-folders.ts`):

- Real: dial/verify de conta (IMAP+SMTP), folder list, thread p/ suggest (headers+texto),
  download de parte. Kerfuffle de paridade resolvido na origem: `utf16.EncodeRune` é só p/
  astral → encode UTF-7 usa `utf16.Encode`.
- Não anunciado por esta lane (nada de capability sem fiação): com as linhas do coordenador
  abaixo, `email-multi-account-v1` e `email-domain-rules-v1` anunciam (produtor real+teste
  e2e). `email-sync-v1` continua NÃO (falta watcher/IDLE alimentando o tracker — cache de
  pastas sozinho não é produtor de progresso); `email-suggest-v1` NÃO (falta adapter de
  modelo one-shot); `email-files-v1` NÃO (handler instala, mas o REF do bridge binary é do
  coordenador — linhas no relatório `email_imap.md` item 3 seguem válidas).

## Linhas do coordenador (exatas)

Âncoras conferidas no HEAD atual.

1. `go/internal/daemon/daemon.go`, dentro do bloco CRM/email, após a linha 211
   (`}` do `if announced := d.router.WithCrmEmailCapabilities...`) e antes do `}` da
   linha 212 — inserir:
   ```go
   		// IMAP/SMTP wire producers (email_wire): multi-account
   		// e domain-rules anunciam com produtor real; sync/suggest/
   		// files seguem atrás de watcher/modelo/bridge REF.
   		if announced := d.router.WithEmailIMAPCapabilities(teamapi.EmailIMAPDeps{
   			Email:  emailStore,
   			Dial:   teamapi.NewEmailWireIMAPDialer(teamapi.EmailWireOptions{}),
   			SMTP:   teamapi.NewEmailWireSMTPVerifier(teamapi.EmailWireOptions{}),
   			Access: teamapi.EmailWireAccessResolver{Store: emailStore},
   		}); len(announced) > 0 {
   			d.logf("daemon: email wire capabilities announced: %v", announced)
   		}
   ```
   Opcional depois (watcher): `Folders: folderCache` com
   `folderCache := &teamapi.EmailWireFolderCache{Dial: <mesmo dialer>, Access: teamapi.EmailWireAccessResolver{Store: emailStore}}`
   e o watcher chamando `folderCache.RefreshFolders(ctx, accountID)` + `tracker.SetProgress`/
   `NotifyEmailIMAPSyncChanged` — só então ligar `Sync`/`OnSyncChanged` (emissor em
   `events.go` conforme `email_imap.md` item 2) para anunciar `email-sync-v1`.
2. Nada mais nesta lane: sem `go.mod`, sem REF novo (files segue o item 3 do relatório
   `email_imap.md`).

## Testes executados

```sh
cd go
gofmt -w internal/teamapi/email_wire_*.go
GOMAXPROCS=4 go build ./internal/teamapi   # OK
GOMAXPROCS=4 go vet ./internal/teamapi     # OK
GOMAXPROCS=4 go test ./internal/teamapi -run TestEmailWire -count=1 -v
# PASS TestEmailWireIMAPOverPipe / IMAPAuthFailureNoLeak / IMAPContextTimeout /
#      IMAPStartTLSRequired / IMAPStartTLSHandshake / MailboxUTF7 /
#      SMTPVerify (starttls-plain, starttls-missing→tls, starttls-auth→auth,
#      implicit-tls-login) / SMTPContextTimeout / VerifyAccountEndToEnd /
#      AccessResolverAndFolderCache / RoutesEndToEnd
# ok github.com/Deivisan/OpenBot-Server/go/internal/teamapi 0.290s
GOMAXPROCS=4 go test ./internal/teamapi -run 'TestEmailWire|TestEmailIMAP' -count=1  # ok 0.296s
GOMAXPROCS=4 go test ./internal/teamapi -race -run TestEmailWire -count=1            # ok 1.537s
```

Gate intermediário do orquestrador pegou 2 asserts meus errados (nome do filho = `Child`;
`&Jjo-` = ☺ U+263A) — corrigidos na origem nos testes; o encode UTF-7 usava
`utf16.EncodeRune` (só astral) e foi trocado por `utf16.Encode(run)` (bug real pego pelo
teste de roundtrip). Cobertura: LOGIN recusado por servidor hostil que ecoa a senha →
erro é só o código; servidor silencioso → `timeout` rápido nos dois protocolos; STARTTLS
ausente → `tls` sem tentar LOGIN; handshake STARTTLS real sobre o pipe; rotas e2e
(add-account verificado+salvo com savesSent, domain-rule-set persistido) com os produtores
wire de verdade.

## Rascunho para docs/go-migration-prompt.md (Progresso)

- Lane `email_wire`: cliente IMAP real mínimo (`email_wire_imap.go`: CAPABILITY/STARTTLS/
  LOGIN/LIST+STATUS/FETCH thread+part, sem dep nova) + verifier SMTP via net/smtp
  (`email_wire_smtp.go`) + resolver/cache (`email_wire_access.go`) atrás das seams da
  `email_imap`. Fiação de 1 bloco no daemon (linhas no relatório) anuncia
  `email-multi-account-v1` e `email-domain-rules-v1` com produtor real testado;
  `email-sync-v1`/`email-suggest-v1`/`email-files-v1` seguem não anunciadas (watcher,
  modelo one-shot, REF do bridge). Testes `TestEmailWire*` verdes focados (0,29s, -race ok).

## Riscos/divergências honestas

- FetchThread lê a mensagem inteira (cap 8 MiB/literal, texto cap 256 KiB) e não converte
  HTML→texto; CHARSET não-UTF8 não é transcodificado. Suggest recebe headers+text/plain.
- Sem pool de conexões (1 conn por DialIMAP; handlers já discam por operação) e sem IDLE:
  o sync engine/watcher continua do coordenador; sem ele `email-sync-v1` não anuncia.
- LOGIN recusado = sempre `auth` (não distinguimos app-password/oauth-only do Bun, que lê
  o texto da resposta — aqui o texto nunca é surfado, de propósito).
- STATUS por pasta é best-effort: servidor que nega STATUS deixa contagens zero (o LIST
  valida a conta). Nomes de pasta em comandos vão em modified-UTF7.
- `EmailWireAccessResolver` devolve o segredo como está gravado hoje (verbatim no store Go);
  quando o host ganhar cipher, este resolver é o único ponto a trocar — até lá, quem ligar
  o `Access` está aceitando a postura atual do store.
- Timeout do `Close` TLS: fechamos a conn crua sob o TLS (padrão `client.close()` do Bun)
  para não travar no close_notify; o LOGOUT precede e é best-effort com deadline de 5s.
