---
lane: email_suggest
status: done
model: Muse Ember 1.1 Free
session: ses_da3e15f36ffeqkYwAkvaKMLkRq
host: pc
updated: 2026-12-09T19:05:00Z
---

# email_suggest — início

Host: PC por brief explícito (`nproc=16`, worktree
`/home/deivi/Projetos/OpenBot-Server-worktrees/go`, branch `go`);
`/sys/class/thermal` existe na máquina x86 e não decide phone aqui
(mesmo critério das lanes `email_imap`/`email_attach`/`email_wire`).
Compilo/testo focado com `GOMAXPROCS=4`. `GOMODCACHE=/home/deivi/go/pkg/mod`
quente.

Objetivo: destravar `email-suggest-v1` implementando o
`EmailIMAPSuggestModel` real sobre `turns.PromptToolless` (one-shot)
e o attach que liga `Suggest:true` com o modelo; `email-files-v1`
só se raw-body/REF já viável. Só arquivos novos `email_suggest_*` em
`go/internal/teamapi/`/`turns/`. Não editar `email_imap_*.go`,
`email_wire_*.go`, `email_attach*.go`, `daemon*.go`, `go.mod`.

Lido: `AGENTS.md`; `docs/lanes/email_imap.md` (seam
`EmailIMAPSuggestModel`, prompt/parse portados, gates por capability)
e `email_attach.md` (`EmailIMAPWiring` gated; `Suggest` só linka com
`Model` suprido — helper nunca constrói modelo);
`docs/go-parity-inventory.md:432,632` (suggest/files gated-off);
Go existente `email_imap_suggest.go` (prompt/parse, `wanted=1/3`),
`email_attach_wiring.go` (`Suggest`+`Model`), `email_sync_attach.go`
(`WithEmailSyncCapabilities` já passa `Model` — é o attach que o
daemon chama hoje, `daemon.go:220`, sem `Model`);
`turns/toolless_driver.go` (`PromptToolless`, `GenerateWorkflowText`
prove como precedente provider/model).
Contrato fork @`5221b9a`: `team-protocol/email-v1.ts`
(suggest `guarded(isEmailSuggestInput)→guarded(isEmailSuggestResult)`,
attachment `fileOnly`), `email-suggest.ts` (provider só se
`isAgentProvider`, senão `null`; model só com provider conhecido;
`generate`→`server`), `email-dictation.ts` (`DictationGenerator`),
`application-services.ts:2925` (email `generateText` =
`generateWorkflowText{effort:null,images:[],light:true}`),
`agent-providers.ts:7-26` (18 `AGENT_PROVIDERS`; Go:
`ProviderMarkersIsAgentProvider` em `provider_markers.go:174`).
Skills: `golang-how-to` + `golang-context`/`golang-testing`/
`golang-security`.

Estado atual (HEAD conferido):
- Daemon já chama `WithEmailSyncCapabilities` (não o
  `EmailIMAPWiring`): passa Dial/SMTP/Access/Folders/OnSyncChanged/
  OnEmailChanged, **sem Model** → `email-suggest-v1` não anunciada.
- `turns.Driver` NÃO implementa `EmailIMAPSuggestModel` ainda
  (só `WorkflowTextGenerator`/`SideQuestionAnswerer`).
- `email-files-v1`: REF do bridge binary para attachment **não
  existe** em `remote/` (só `refAttachmentPreview`);
  `ResolveEmailIMAPAttachment`/`DecodeEmailIMAPAttachmentInput`
  prontos em `email_imap_handlers.go:136,188`, mas registrar o REF
  exige `remote/bridge_binary.go`+`rpc.go`+campo no Glue =
  arquivos do coordenador, fora do prefixo desta lane. Logo:
  **files bloqueado nesta lane** (documentado, sem fabricar).

Plano (só arquivos novos, prefixo `email_suggest_`):
1. `go/internal/turns/email_suggest_driver.go` — `(*Driver)`
   implementa `teamapi.EmailIMAPSuggestModel` via `PromptToolless`:
   regra Bun de provider/model (conhecido→`provider/model`, senão
   default da sessão), timeout do ctx, erros sanitizados.
2. `go/internal/teamapi/email_suggest_attach.go` — wiring que monta
   o modelo a partir de um one-shot func seam e entrega
   `EmailIMAPWiringOptions`/attach com `Suggest:true` gated
   (typed-nil safe, zero-value safe), p/ quem não chama o sync attach.
3. Testes herméticos: turns com `AttachToollessClientFactory` fake;
   teamapi com fake model/fake dialer (padrão `email_attach_test`).
4. Coordinator lines: daemon `Model: d.turns` no bloco existente
   (após `d.turns` existir — conferir ordem no `daemon.go` atual) e,
   se usar `EmailIMAPWiring`, `Suggest:true`+`Model:d.turns`.
   Sem modelo/rede real; nenhuma capability anunciada por esta lane.

## Entrega (marco final)

Arquivos criados (só novos, prefixo único; nenhum existente tocado,
`go.mod` intocado — só stdlib + pacotes do repo):

- `go/internal/turns/email_suggest_driver.go` — `(*Driver)`
  implementa `teamapi.EmailIMAPSuggestModel` via
  `PromptToolless` (uma geração efêmera, sem persistir/emitir):
  regra Bun de `suggestReplies` (`email-suggest.ts:219-222`) —
  provider só honrado se `isAgentProvider` (aqui
  `teamapi.ProviderMarkersIsAgentProvider`); provider
  desconhecido/ausente descarta provider **e** model; provider
  conhecido sem model roda o default da sessão (mesma
  divergência documentada de `GenerateWorkflowText` vs
  `chooseTextModel`); model já qualificado com `/` vai verbatim,
  senão vira `provider/model`; deadline do ctx é cavalgado como
  no `GenerateWorkflowText`. Mais `EmailSuggestModel` lazy +
  `NewEmailSuggestModel(get)`: resolve o driver a cada chamada;
  getter nil → interface nil (gate não anuncia produtor morto).
- `go/internal/teamapi/email_suggest_attach.go` —
  `NewEmailSuggestModel(fn)` adapta
  `EmailSuggestGenerateFunc` ao seam (fn nil → interface nil;
  wrapper zero falha fechado, sem panic); `(EmailIMAPWiringOptions).WithEmailSuggest(model)`
  liga `Suggest:true`+`Model` só com modelo presente e
  não-typed-nil (reusa `emailAttachNonNil`), forçando
  `Suggest:false` sem modelo; `AttachEmailSuggestWiring(router, store, opts, model)`
  é a forma one-call (monta wiring gated + attach, nil router = nil).
- `go/internal/turns/email_suggest_driver_test.go` — testes
  herméticos sobre o fake ACP de `toolless_driver_test.go`
  (`AttachToollessClientFactory`, TempDir, zero rede/processo):
  tabela da regra provider/model (8 casos), geração completa
  (prompt atrás da instrução toolless, `SetModel` estrito,
  shutdown, store intocado, zero eventos), default sem
  `SetModel`, erros (driver nil, prompt vazio sem criar client,
  falha de transporte), cancelamento do chamador, resolver lazy.
- `go/internal/teamapi/email_suggest_attach_test.go` — adapter
  func (nil→nil, repasse exato, erro propagado, ctx nil
  substituído, wrapper zero fechado), gating do
  `WithEmailSuggest` (presente/nil/typed-nil), round-trip de
  rota `/v1/email/suggest` via `AttachEmailSuggestWiring`
  (anuncia + responde 1 reply parseado; provider/model chegam
  ao modelo; prompt carrega a thread) e off honesto sem modelo.

Implementado × bloqueado:

| capability | estado |
|---|---|
| `email-suggest-v1` | **produtor real pronto** (adapter `turns` sobre `PromptToolless` + wiring `Suggest:true`). **Não anunciada por esta lane** — o daemon ainda não passa `Model`; anuncia com a linha do coordenador 1 abaixo (rota + produtor + teste presentes). |
| `email-files-v1` | **bloqueada, não fabricada**: o REF do bridge binary para `/v1/email/attachment` não existe em `remote/` e registrá-lo exige `bridge_binary.go`+`rpc.go`+campo no Glue (coordenador, fora do prefixo). `ResolveEmailIMAPAttachment`/`DecodeEmailIMAPAttachmentInput` já existem (`email_imap_handlers.go:136,188`). Segue o item 3 abaixo. |

## Linhas do coordenador (exatas)

Âncoras conferidas no HEAD atual (`daemon.go:218-228,627`;
`bridge_binary.go:177`; `rpc.go:155-159`).

1. **Recomendada (caminho atual do daemon, 1 linha).**
   `go/internal/daemon/daemon.go`, no literal
   `WithEmailSyncCapabilities` (linhas 220-228), após
   `Access: emailAccess,` (linha 224), inserir:
   ```go
   			Model:  turns.NewEmailSuggestModel(func() *turns.Driver { return d.turns }),
   ```
   Por quê lazy: o bloco de email roda na linha 220, **antes** de
   `d.turns = turns.New(...)` (linha 627); `Model: d.turns` ali
   capturaria um `*Driver` typed-nil numa interface não-nil — o
   gate anunciaria `email-suggest-v1` com produtor morto (toda
   chamada falharia `server`). O resolver lê `d.turns` a cada
   chamada; quando o attach roda o driver ainda é nil, mas
   nenhum peer chama suggest antes do construtor terminar, e
   qualquer chamada nesse meio-janela falha fechado
   (`errEmailSuggestUnavailable` → código `server`).
   Esperado no log: `email-suggest-v1` junto de multi-account/
   domain-rules/sync. Alternativa equivalente só se o bloco
   inteiro for movido para depois da linha 627: `Model: d.turns,`.
2. **Alternativa via `EmailIMAPWiring`** (só se o coordenador
   trocar o attach de sync pelo de `email_attach` — **nunca os
   dois**, double-wrap). Substituir o bloco das linhas 218-234
   pela chamada one-call do helper desta lane:
   ```go
   		if announced := teamapi.AttachEmailSuggestWiring(d.router, emailStore, teamapi.EmailIMAPWiringOptions{
   			MultiAccount:   true,
   			DomainRules:    true,
   			OnEmailChanged: d.emitEmailChanged,
   		}, turns.NewEmailSuggestModel(func() *turns.Driver { return d.turns })); len(announced) > 0 {
   			d.logf("daemon: email IMAP capabilities announced: %v", announced)
   		}
   ```
   (perde o watcher de sync — por isso a linha 1 é a recomendada.)
3. **`email-files-v1` (quando o coordenador registrar o REF)** —
   exatamente o item 3 de `docs/lanes/email_imap.md`, âncoras atuais:
   - `go/internal/remote/bridge_binary.go` após `refAttachmentPreview`
     (linha 177): novo `refEmailAttachment(peerID, peer, body)` —
     gate `bridgeBinaryAuthedPeer`, decode via
     `teamapi.DecodeEmailIMAPAttachmentInput(body)` (400), resolve
     via `teamapi.ResolveEmailIMAPAttachment(ctx, g.emailIMAP, input)`,
     sucesso via `g.bridgeBinaryFileResult(...)`.
   - `go/internal/remote/remote.go` (`type Glue`): campo
     `emailIMAP teamapi.EmailIMAPDeps`, setado com os mesmos seams.
   - `go/internal/remote/rpc.go`, no switch `method == "POST"`
     (linha 155): `case teamapi.EmailAttachmentRoute: return g.refEmailAttachment(peerID, peer, body)`.
   - Só então `FilesBridgeWired: true` no attach (linha 1) +
     `Model` idem. Até lá, files não anuncia — correto.

## Testes executados

```sh
cd go
gofmt -w internal/turns/email_suggest_driver.go internal/turns/email_suggest_driver_test.go internal/teamapi/email_suggest_attach.go internal/teamapi/email_suggest_attach_test.go
GOMAXPROCS=4 go build ./internal/teamapi ./internal/turns   # OK
GOMAXPROCS=4 go vet ./internal/teamapi ./internal/turns     # OK
GOMAXPROCS=4 go test ./internal/turns -run 'TestEmailSuggest' -count=1 -v
# PASS ModelID (8 subcasos) / DriverGeneration /
#      DriverDefaultModel (3) / DriverErrors /
#      DriverCallerCancellation / ModelLazyResolver
# ok .../internal/turns 0.094s
GOMAXPROCS=4 go test ./internal/teamapi -run 'TestEmailSuggest' -count=1 -v
# PASS ModelFuncAdapter / WithEmailSuggestOptions (nil+typed-nil) /
#      AttachRoundTrip / AttachHonestOff
# ok .../internal/teamapi 0.042s
GOMAXPROCS=4 go test ./internal/teamapi -run 'TestEmailSuggest|TestEmailIMAP|TestEmailIMAPWiring|TestEmailWire|TestCrmEmailWire' -count=1  # ok 0.361s
GOMAXPROCS=4 go test ./internal/turns -run 'TestEmailSuggest|TestToolless' -count=1   # ok 0.180s
GOMAXPROCS=4 go test ./internal/turns -race -run 'TestEmailSuggest' -count=1         # ok 1.121s
GOMAXPROCS=4 go test ./internal/teamapi -race -run 'TestEmailSuggest' -count=1       # ok 1.041s
```

Sem modelo/rede real: transporte ACP é o fake de
`AttachToollessClientFactory`; IMAP é o fake session das lanes
`email_imap`/`email_attach`. Nenhuma capability anunciada por
esta lane no daemon (nenhum compartilhado editado).

## Rascunho para docs/go-migration-prompt.md (Progresso)

- Lane `email_suggest`: `EmailIMAPSuggestModel` real sobre
  `turns.PromptToolless` (`turns/email_suggest_driver.go`, regra
  Bun provider/model via `ProviderMarkersIsAgentProvider`) +
  resolver lazy p/ a ordem do daemon + wiring gated
  `Suggest:true` em `teamapi/email_suggest_attach.go`
  (`AttachEmailSuggestWiring`). Testes herméticos verdes nas
  duas packages (focados + vizinhos + `-race`). Falta 1 linha do
  coordenador no daemon (`Model: turns.NewEmailSuggestModel(...)`
  no `WithEmailSyncCapabilities`) p/ anunciar `email-suggest-v1`;
  `email-files-v1` segue bloqueada no REF do bridge (coordenador).

## Riscos/divergências honestas

- Provider conhecido sem model: Bun escolheria o default do
  provider (`chooseTextModel`); aqui roda o default da sessão —
  mesma divergência já documentada em `GenerateWorkflowText`.
  `light: true` do Bun não tem superfície em `ToollessRequest`.
- O resolver lazy anuncia `email-suggest-v1` no attach (antes de
  `turns.New` na mesma construção); chamadas só são possíveis
  após o daemon servir, quando `d.turns` já existe. Chamadas na
  janela intermediária falham fechado, nunca silenciosas.
- Postura do `PromptToolless` herdada: sem hard tool-refusal no
  ACP hoje (documentado em `toolless_driver.go`) — prompt pede
  JSON-only e a sessão é efêmera em cwd temporário vazio.
- Erros do modelo nunca vazam prompt/thread ao peer: o handler
  de `email_imap` mapeia qualquer erro para o código genérico
  `server`; o adapter não adiciona conteúdo ao erro além do wrap
  do `PromptToolless` (que inclui no máximo o id do modelo).
- `email-files-v1` não destravada: sem o REF, anunciar seria
  fabricar produtor (o codec Bun é `fileOnly`).
