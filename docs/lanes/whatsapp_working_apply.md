---
lane: whatsapp_working_apply
status: done
model: Muse Ember 1.1 Free
session: unknown
host: pc
updated: 2026-12-09T15:50:41-03:00
---

# whatsapp_working_apply — fiação ingress+daemon de whatsapp-working-message-v1

## Início
- Host PC declarado pela lane (nproc 16; diretório thermal presente como em PC comum — build/test focados na package, conforme brief).
- Lidos: `AGENTS.md`, `docs/lanes/whatsapp_working.md` (linhas 1–3 e resto), `go/internal/connectors/whatsapp_working_producer.go`, `whatsapp_working_whatsmeow.go`, `whatsapp_ingress.go`, `whatsapp_caps.go`, `go/internal/daemon/daemon.go` (bloco status), `go/internal/daemon/whatsapp_wiring.go`, `go/internal/teamapi/whatsapp_status_caps.go`. Skills: `golang-how-to` + `golang-context` + `golang-testing`.
- Estado de partida: producer já existia (`WhatsAppWorkingProducer.Start/Live/Run`, handle `Update/ReplaceFirstChunk/FinishStopped/Clear`, attach `WithWhatsAppWorkingProducer`); faltava o wrapper de ingress chamável em 2–3 linhas + o attach nomeado de daemon.

## Arquivos criados
- `go/internal/connectors/whatsapp_working_apply.go` — `WhatsAppWorkingIngress` (wrapper nil-safe sobre producer+handle; **não** guarda ctx — cada método recebe o ctx do chamador): `Live` (capability do producer), `Started`/`MessageID`/`Handle`, `Clear` (settle deferred), `FinishStopped` (settle stopped), `Update`/`ReplaceFirstChunk` (seams do producer). Construtor `(e *WhatsAppEngine) StartWhatsAppWorkingIngress(ctx, ws, msg)` sempre não-nil (nil engine → wrapper inerte). Attach `WithWhatsAppWorkingApply(router, producer)` delegando ao attach existente: anuncia só com `Live()`, nunca status-reactions.
- `go/internal/connectors/whatsapp_working_apply_test.go` — 6 testes herméticos (fake session editor-capable + fake turn, zero rede/userData): lifecycle start→turn→defer Clear, settle stopped em `turns.ErrInterrupted`, progress+replace via wrapper, gates (grupo/pref-off/ctx cancelado/sem-editor), attach só-Live, nil-safety (engine/wrapper nil).
- `docs/lanes/whatsapp_working_apply.md` — este relatório.
- Nenhum arquivo compartilhado/proibido editado (`whatsapp_working_*.go`, `whatsapp_ingress.go`, `daemon*.go`, `go.mod` intocados; `daemon.go` já estava `M` por outras lanes antes desta).

## Linhas do coordenador (exatas — ingress + daemon no mesmo batch)

Âncoras por snippet (+ linha atual em 2026-12-09T15:50; `daemon.go` está sendo editado por lanes paralelas, os números derivam).

### 1. Ingress — start + defer clear
`go/internal/connectors/whatsapp_ingress.go`, em `receiveWhatsAppMessage`, **imediatamente antes** da linha 377 (`turnID, reply, err := run(ctx)` — depois da seleção de `run` nos blocos 361–375; `ctx`/`workspaceID`/`msg` em escopo):
```go
	working := e.StartWhatsAppWorkingIngress(ctx, workspaceID, msg)
	defer working.Clear(ctx)
```
Âncora um pouco depois da proposta da lane anterior (após `react("received", true)`, linha 332): aqui o post acontece no início do turno (activity-started do Bun) e o retorno antecipado "no thread and no turn runner" (371–375) não posta+apaga à toa. O `defer Clear` cobre busy/falha/falha-de-postar-resposta/done.

### 2. Ingress — turno interrompido vira "Stopped."
Mesmo arquivo, ramo atual (linhas 386–389):
```go
		} else if errTelegramTurnInterrupted(err) {
			react("stopped", true)
			return
		}
```
inserir `working.FinishStopped(ctx)` antes de `react("stopped", true)`. O `defer Clear` do item 1 vira no-op (settle idempotente).

### 3. Daemon — anunciar só com producer Live
`go/internal/daemon/daemon.go`, bloco atual linhas 962–967; manter a chamada de reactions como está, corrigir o comentário e acrescentar o attach **depois** do `}` desse `if` (antes do `}` do bloco, linha 968):
```go
		// Status reactions have a live producer once the engine is
		// built (the ingress gate reads the sealed preference);
		// working-message posts from the ingress and announces
		// only with a live producer (attach gates on Live).
		if announced := d.router.WithWhatsAppStatusCapabilities(d.whatsAppEngine != nil, false); len(announced) > 0 {
			d.logf("daemon: whatsapp status capabilities announced: %v", announced)
		}
		if announced := connectors.WithWhatsAppWorkingApply(d.router, d.whatsAppEngine.WhatsAppWorkingProducer()); len(announced) > 0 {
			d.logf("daemon: whatsapp working-message capability announced: %v", announced)
		}
```
`connectors` já importado (`daemon.go:33`). Engine nil é seguro: `WhatsAppWorkingProducer()` em receiver nil retorna nil e o attach não anuncia. **Só anunciar junto com os itens 1–2 no mesmo batch** (postar sem anunciar esconde a capability; anunciar sem postar anuncia produtor que nunca posta).

### 4. (Cosmético, opcional) comentários obsoletos
- `whatsapp_ingress.go:42-46`: remover o bullet "No working status post" do header.
- `teamapi/whatsapp_status_caps.go:19-22`: "no status-post producer yet" fica falso após o batch.

## Testes (PC, focados — executados)
- `gofmt -l` limpo nos 2 arquivos novos.
- `GOMAXPROCS=4 go build ./internal/connectors` → **BUILD_OK**; `go vet ./internal/connectors` → **VET_OK**.
- `GOMAXPROCS=4 go test ./internal/connectors -run 'TestWhatsAppWorkingApply' -count=1 -v` → **PASS** (6 funcs: Lifecycle, StoppedSettle, ProgressAndReplace, Gates×4 subtests, AttachOnlyLive, NilSafety).
- Regressão vizinha: `go test ./internal/connectors -run 'TestWhatsAppWorking|TestWhatsAppIngress|TestWhatsAppStatus' -count=1` → **ok** (0,482s).
- Nota honesta de ambiente: a primeira tentativa de build falhou por arquivo untracked de lane paralela (`teamapi/mcp_signin_store.go`, helpers ainda não definidos); a lane dona corrigiu segundos depois e o ciclo acima rodou verde. Nada dos meus arquivos causou nem precisou de toque alheio.

## Implementado vs bloqueado
- Implementado: wrapper de ingress completo (start/live/started/clear/stopped + seams update/replace) delegando ao producer real sem editar arquivos proibidos; attach `WithWhatsAppWorkingApply` condicionado a `Live()`; testes herméticos verdes com fake session/turn reproduzindo o fluxo exato das linhas do coordenador (inclusive o ramo `errTelegramTurnInterrupted`).
- Bloqueado/fora (coordenador): as 3 inserções acima em arquivos compartilhados — por isso **não anunciada nesta lane**: o attach existe e está testado, mas ninguém chama com producer ligado até o batch ingress+daemon pousar. Com o batch, anunciar é correto: rotas (`WhatsAppStatusRoutes`) + produtor real (sessão whatsmeow editor-capable) + testes.
- Adiados deliberados: progress real (sem fonte no runner Go hoje; `Update` é seam testada), edição do placeholder na resposta via `ReplaceFirstChunk` (API exposta no wrapper, wiring opcional futuro), menu "Reply stop to stop." (sem menu registry no ingress Go; herdado da lane anterior).

## Rascunho p/ `docs/go-migration-prompt.md` (Progresso)
- whatsapp_working_apply: wrapper `WhatsAppWorkingIngress` (start/defer-clear/stopped nil-safe sobre o producer) + attach `WithWhatsAppWorkingApply` (só anuncia com producer Live) em `connectors`, testes herméticos verdes, sem anúncio. Pendente coordenador (mesmo batch): 2 inserções no ingress (`StartWhatsAppWorkingIngress`+`defer Clear` antes de `run(ctx)`, `FinishStopped` no ramo interrupted) + attach no daemon após `WithWhatsAppStatusCapabilities`.

## Riscos/divergências honestas
- O construtor sempre retorna wrapper não-nil: `working != nil` **não** significa "postou" — quem precisar saber usa `Started()` (documentado no godoc).
- Os testes dirigem o wrapper com fake turn em closure espelhando os snippets do coordenador; **não** exercitam `receiveWhatsAppMessage` em si, porque a fiação é do coordenador. Após o batch, a regressão `TestWhatsAppIngress*` existente segue verde, mas um teste de integração ingress-com-working-post fica como follow-up recomendado ao orquestrador.
- `Live()` com zero sessões linkadas confia no tipo da sessão do transport (semântica herdada do producer, inalterada aqui); transporte fake em teste de daemon pode anunciar errado — produção só tem whatsmeow.
- Settle de sucesso continua post-fresh + delete (Bun edita o placeholder): visível igual, +1 mensagem no chat; `ReplaceFirstChunk` fecha a paridade quando o coordenador quiser.
- Números de linha do `daemon.go` derivam com as lanes paralelas ativas — as âncoras por snippet acima são o contrato.
