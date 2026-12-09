---
lane: whatsapp_working
status: done
model: Muse Ember 1.1 Free
session: unknown
host: pc
updated: 2026-12-09T15:20:00-03:00
---

# whatsapp_working — whatsapp-working-message-v1 producer

## Início
- Host PC declarado (worktree PC, nproc 16); thermal dir presente como em PC comum — instrução da lane: build/test focado.
- Lidos: AGENTS.md, `docs/lanes/whatsapp_status.md`, contrato `whatsapp-working-message-v1.ts` @5221b9a, Bun `whatsapp-driver.ts`/`messaging-service.ts`/`whatsapp-connect.ts:422-430`, Go engine/ingress/status_prefs/transport/whatsmeow, precedente `telegram_working.go`, manifesto `teamapi/whatsapp_status_caps.go`.

## Evidência (fork @5221b9a + Go existente)
- Bun: `postsStatus = workingMessage && !isJidGroup` (whatsapp-connect.ts:427-430); started posta `"Working on it…"` (+ menu Stop via #statusText), progress edita (cap 1_000), finished edita o placeholder no 1º chunk sem mentions dentro de `EDIT_WINDOW_MS`=14min senão posta+remove, sem texto remove, stopped edita `"Stopped."` (messaging-service.ts:2102-2240, whatsapp-driver.ts:61,189-274).
- Go: sessão seam sem edit/delete; cliente whatsmeow acessível no mesmo package → `EditText/DeleteText` (BuildEdit/BuildRevoke) em arquivo novo tornam o producer real sem editar arquivos proibidos. Sem editor, postar deixaria placeholder órfão → gate honesto: só posta com sessão editor-capable.
- Go ingress não resolve menu de texto ("stop" é msg comum) → post sem menu "Reply stop to stop." (divergência deliberada documentada no código). Runner Go não emite progress → `Update` é seam p/ produtor futuro, testada, ainda sem chamador em produção.

## Arquivos criados
- `go/internal/connectors/whatsapp_working_producer.go` — `WhatsAppWorkingProducer` (Start/Live/Run decorator), `WhatsAppWorkingHandle` (Update/ReplaceFirstChunk/FinishStopped/Clear idempotentes+fio nil-safe), interface opcional `WhatsAppWorkingEditor`, janela 14min, cleanup `WithoutCancel` com timeout, attach `WithWhatsAppWorkingProducer(router, producer)`.
- `go/internal/connectors/whatsapp_working_whatsmeow.go` — `EditText`/`DeleteText` da sessão whatsmeow real (BuildEdit/BuildRevoke + recordSent). Coordenador NÃO deve re-adicionar no `whatsapp_whatsmeow.go`.
- `go/internal/connectors/whatsapp_working_producer_test.go` — 8 testes herméticos (fake session+editor, zero rede).

## Testes (PC, focados — executados)
- `gofmt -l` limpo; `GOMAXPROCS=4 go build ./internal/connectors` OK; `go vet ./internal/connectors` OK.
- `GOMAXPROCS=4 go test ./internal/connectors -run 'TestWhatsAppWorking|TestWithWhatsAppWorking' -count=1 -v` → **PASS** (8 testes: post/update/clear, gates grupo/pref-off/sem-editor, cancelamento + settle pós-cancel, replace vs decline por mention, expiração 14min, falhas de send/edit degradam, decorator Run, nil-safety + attach).
- Regressão vizinha: `go test ./internal/connectors -run 'TestWhatsApp' -count=1` → ok.

## Linhas do coordenador (exatas; daemon.go anda sendo editado por outras lanes — âncoras por snippet)

### 1. Ingress — postar + limpar
`go/internal/connectors/whatsapp_ingress.go`, em `receiveWhatsAppMessage`, logo após a linha 332 (`react("received", true)` — depois dos guards de sessão/agente/runner), inserir:
```go
	working := e.startWhatsAppWorking(ctx, workspaceID, msg)
	defer working.Clear(ctx)
```
Efeito: posta só com pref on + não-grupo + sessão editor; apaga no fim (resposta segue por `postWhatsAppAnswer` como hoje). Opcional depois: trocar o post da resposta por `working.ReplaceFirstChunk(ctx, chunks[0])` + resto — API pronta, não exigida.

### 2. Ingress — turno interrompido vira "Stopped."
Mesmo arquivo, ramo atual (linhas 386-389):
```go
		} else if errTelegramTurnInterrupted(err) {
			react("stopped", true)
			return
		}
```
inserir `working.FinishStopped(ctx)` antes de `react("stopped", true)`. O `defer working.Clear(ctx)` do item 1 vira no-op (settle idempotente).

### 3. Daemon — anunciar só com producer ligado
`go/internal/daemon/daemon.go`, bloco atual linhas 919-924; substituir o `false` hardcoded anexando o attach após o bloco (manter a chamada de reactions como está):
```go
		if announced := connectors.WithWhatsAppWorkingProducer(d.router, d.whatsAppEngine.WhatsAppWorkingProducer()); len(announced) > 0 {
			d.logf("daemon: whatsapp working-message capability announced: %v", announced)
		}
```
e ajustar o comentário 919-921 ("working-message still has no status-post producer" → producer existe; anúncio condicionado ao attach). `connectors` já importado no daemon. Só anunciar junto com o item 1 (fiação ingress+attach no mesmo batch, como whatsapp_caps).

### 4. (Cosmético, opcional) `whatsapp_ingress.go:42-46` — remover o bullet "No working status post" do header.

## Implementado vs bloqueado
- Implementado: producer completo (post/update/settle/limpar) sobre sessão real via arquivo novo do adapter; gates de preferência/grupo herdados de `whatsappPostsStatus`; janela de edição; cancelamento (não posta cancelado, progress cai, settle sobrevive via WithoutCancel limitado); attach de anúncio condicionado a `Live()`; testes herméticos verdes.
- Bloqueado/fora: fiação ingress+daemon (linhas acima, arquivos do coordenador); progress real no runner (sem fonte hoje); menu Stop por texto (sem menu registry no ingress Go); edição do placeholder na resposta (API pronta, wiring opcional).
- Anúncio: **não anunciada nesta lane** — attach existe mas ninguém chama com producer ligado até o coordenador fiar os itens 1-3 no mesmo batch. Com a fiação, anunciar é correto: rota (`WhatsAppStatusRoutes`, lane whatsapp_status) + produtor real (sessão whatsmeow com editor) + testes.

## Rascunho p/ `docs/go-migration-prompt.md` (Progresso)
- whatsapp_working: producer de `whatsapp-working-message-v1` implementado em `connectors` (post/update/settle, editor real no whatsmeow em arquivo novo, testes herméticos verdes, sem anúncio). Pendente coordenador: 2 inserções no ingress (`startWhatsAppWorking`+`defer Clear`, `FinishStopped`) + attach no daemon substituindo o `false` de `WithWhatsAppStatusCapabilities` no mesmo batch.

## Riscos/divergências honestas
- Post sem menu "Reply stop to stop." (Bun inclui): ingress Go não resolve texto-menu; menu seria UI mentirosa. Re-adicionar quando o registry de menus existir.
- Settle padrão do wiring proposto posta resposta fresca + apaga placeholder (Bun edita o placeholder): visível igual, perde 1 msg a menos no chat; `ReplaceFirstChunk` fecha a paridade quando o coordenador quiser.
- `Live()` com zero sessões linkadas confia no tipo da sessão do transport (whatsmeow sempre editor-capable após o arquivo novo); com sessão viva sem editor, Live=false. Transporte fake em testes de daemon pode anunciar errado — produção só tem whatsmeow.
- Revoke/edit dependem da janela do servidor WhatsApp além dos 14min locais; falhas degradam p/ log (nunca falham o turno) — placeholder pode sobrar se o delete for recusado fora da janela, igual ao risco já aceito no decode do Bun.
- Método em `teamapi.Router` não pode morar em `connectors`: attach é função livre `connectors.WithWhatsAppWorkingProducer(router, producer)` delegando a `WithWhatsAppStatusCapabilities(false, live)`.
