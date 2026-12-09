---
lane: whatsapp_agent_transport
status: done
model: Muse Ember 1.1 Free (opencode-go/muse-ember-1.1-free)
session: unknown
host: pc
updated: 2026-12-09T14:58:45-03:00
---

# whatsapp_agent_transport — relatório vivo

## Início
- Host: brief diz PC; `nproc=16`. Detecção por `/sys/class/thermal` deu "phone"
  neste PC (diretório existe), prevalece o brief + nproc: PC, build/test focado permitido.
- Worktree: `/home/deivi/Projetos/OpenBot-Server-worktrees/go`, branch `go`.
- Fork pin: `/home/deivi/Projetos/openbot-0850` @ `5221b9a` (confirmado via git rev-parse).
- Objetivo: fechar `whatsapp-agent-connector-v1` com transport Cloud API
  (polling `GET /agent/v1/updates`, Bearer, backoff, limite 5, entrega ao turno)
  + anúncio só com transport vivo. Arquivos novos apenas:
  `go/internal/connectors/whatsapp_agent_transport.go` e
  `go/internal/connectors/whatsapp_agent_transport_test.go`.
- Não editar: `whatsapp_agent_connector.go`, `daemon*.go`, `routes.go`, `go.mod`.

## Leitura em curso
- AGENTS.md lido; inventário §connectors linha 388 (MISSING/anunciado na tabela antiga,
  mas lane anterior já criou rotas/service — verificar estado real no Go).
- A ler: contrato TS, Bun driver/api/messaging-service, Go
  `whatsapp_agent_connector.go`, `whatsapp_ingress.go`, `messaging.go`,
  e padrão de transport existente (telegram/slack) para espelhar estilo.

## Leitura concluída — desenho
- Contrato TS (46 linhas): capability `whatsapp-agent-connector-v1`, 3 rotas admin já servidas pela lane anterior.
- Bun `whatsapp-agent-api.ts`: origin `https://api.whatsapp.com`, `GET /agent/v1/updates?limit=100&timeout=<s>[&offset=]`, Bearer; 204 = página vazia; timeout HTTP = poll+15s; erros: 401/código 190/400+código 100 → invalid_token, 409/código 1752041 → pollReplaced, 429 → rateLimited.
- Bun `whatsapp-agent-driver.ts` `WhatsAppAgentTransport.#poll`: waitSeconds começa 0, após sucesso vira 25 (long-poll); falhas genéricas: `reconnecting` + sleep `min(60s, 2s·2^min(failures,5))` (failures incrementado antes → 1ª espera 4s); replaced → sleep 60s + estado `error`; rateLimited → sleep 60s + `rate_limited`; invalid_token → reporta e sai. `#receive`: names→mapa, owner = último `from`, evento por mensagem (reaction drop; timestamp inválido/>24h drop; sem texto e sem mídia drop; mídia→arquivo; dedupKey `from:id`), offset avança e persiste com owner quando muda.
- Go existente: `WhatsAppAgentService` (mesmo pacote) guarda conns com token/offset/owner/state e Overview lê `conn.state` — transport escreve state/offset/owner sob `svc.mu` (token-checked) e persiste offset/owner nas credenciais seladas (mesmas chaves Bun). Runner existente = shape `Registry.TurnRunner` (`messaging.go:336`). Helpers reutilizados: `telegramSleepDefault`, `errTelegramTurnBusy`, `whatsAppChunks`, `truncateUTF16`, `messagingConnectionID`.
- Daemon hoje: `WhatsAppAgent` NÃO fiado (sem hits em daemon/teamapi/routes.go). TurnRunner é ligado em `daemon.go:671` (bloco `if d.connectors != nil`, após `d.ctx` em :476; `Close` cancela `d.ctx` em :864) → transport deve nascer ali.

## Marcos
- [x] início / relatório criado
- [x] leitura concluída
- [x] `whatsapp_agent_transport.go` criado
- [x] `whatsapp_agent_transport_test.go` criado
- [x] gofmt/build/vet/test focado executados
- [x] linhas do coordenador + relatório final

---

# Relatório final

## 1. Arquivos criados

- `go/internal/connectors/whatsapp_agent_transport.go` (1251 linhas) — transport Cloud API completo: cliente HTTP injetável (`WhatsAppAgentTransport`: FetchUpdates/SendText/MarkRead + Probe), classificação de erros Bun, loop de polling por conexão com backoff/cancelamento (`WhatsAppAgentTransportManager`), dedup 2000, filtro 24h/reaction/vazio, entrega ao runner com reply de volta, estado honesto no serviço, persistência de offset/owner, attach `WithWhatsAppAgentTransport`.
- `go/internal/connectors/whatsapp_agent_transport_test.go` (808 linhas) — testes herméticos: servidor Cloud API fake em loopback (`httptest`, roteirizado) + runner fake gravador; zero rede externa, zero token real.
- `docs/lanes/whatsapp_agent_transport.md` — este relatório.

Nenhum arquivo existente editado. `git status` confirma: só os 3 arquivos acima como untracked desta lane.

## 2. Implementado vs. adiado/bloqueado (evidência do fork @ `5221b9a`)

Implementado, espelhando `whatsapp-agent-api.ts`/`whatsapp-agent-driver.ts`:

- **Polling**: `GET {origin}/agent/v1/updates?limit=100&timeout=<s>[&offset=]` com Bearer; timeout HTTP = poll+15s grace via contexto; 204 = página vazia (sucesso); `waitSeconds` 0 → 25 após primeiro sucesso; `next_offset` obrigatório.
- **Classificação de erros** (`apiFailure`): 401 / código 190 / 400+código 100 → `ErrWhatsAppAgentInvalidToken` (estado `invalid_token`, loop morre e o rescan não ressuscita o mesmo token); 409 / código 1752041 → `ErrWhatsAppAgentPollReplaced` (estado `error`, espera 60s); 429 → `ErrWhatsAppAgentRateLimited` (estado `rate_limited`, espera 60s); resto → `reconnecting` + backoff `min(60s, 2s·2^min(failures,5))` com failures pré-incrementado (1ª espera 4s), via `whatsappAgentRetryWait` testada.
- **Loop por conexão**: 1 goroutine/conexão sob um manager com ctx pai (cancelamento + `Stop()` com wait); token-checked a cada volta (disconnect/reconnect com token novo encerra o loop velho; manager respawna). Cap defensivo de **5 loops** (`whatsappAgentMaxConnections`, ordem por workspaceId) — o limite de conexões já era imposto no Connect da lane anterior.
- **Estado honesto**: escreve `state` na conexão sob `svc.mu` (token-checked): `connected` só após página 200/204 com sucesso; antes disso o overview continua `connecting` (default do serviço). Nunca fabrica `connected`.
- **Receive/dedup/limite**: contatos→mapa de nomes; owner = último `from` de cada mensagem; filtros Bun #event (reaction drop, timestamp inválido/>24h drop, sem texto e sem mídia drop); mídia→arquivo (nome/mime derivados como `inboundFile`); dedup `<from>:<id>` janela 2000; offset avança por página e persiste (com owner, quando muda) nas credenciais seladas nas chaves Bun — read-modify-write com re-check do token.
- **Entrega ao turno**: runner injetável no shape exato de `Registry.TurnRunner`; sem orquestrador → texto Bun `whatsappNoAgent` via POST; senão mark-read best-effort (typing) + turno + reply chunkado (`whatsAppChunks`) via `POST /agent/v1/messages`; `turn_busy` → texto Bun `busy`; outro erro → log por classe, nada postado. Texto da mídia sem download: nomes dos arquivos (fallback fileNames do Bun).
- **Probe**: `(*WhatsAppAgentTransport).Probe` satisfaz `WhatsAppAgentProbeFace` (mesma 1ª chamada do connect do Bun; refused encapsula `ErrWhatsAppAgentTokenRefused`) — uma instância pode ser Driver do serviço e engine do manager.
- **Attach**: `WithWhatsAppAgentTransport(ctx, router, svc, opts) ([]string, *Manager)` — anexa rotas se router≠nil; retorna `[whatsapp-agent-connector-v1]` **só com transport vivo** (svc + runner + Start ok), senão `nil, nil`. `Start` recusa sem runner (poll sem entrega avançaria offset comendo mensagens).

Adiados/bloqueados (honestos, sem produtor no host Go):

- **Download de mídia inbound** (docs: arquivos da mensagem são `google-drive`-like drafts em outras lanes via store; aqui o seam de download Cloud API `GET /agent/v1/media/{id}` + hosts confiáveis do Bun não foi trazido — mídia entra como nomes no texto).
- **Menus de aprovação por texto** ("1"/"approve"/"yes" → action): dependem de posts outbound com botões registrados (`rememberMenu` do driver Bun); sem produtor de botão no Go, o texto vai ao turno como mensagem comum.
- **Working status post / stop, reações além do mark-read, recent-context no prompt** (Bun grava `recent` 200 p/ contexto): sem produtor equivalente nesta lane; turno roda na 1ª task thread via `TurnRunner` (daemon já liga assim p/ Telegram fallback).
- **Anúncio**: NÃO anunciado por esta lane (manifest é `teamapi`, arquivo do coordenador). O gate correto é `len(announced)>0` do attach + probe real no serviço — linhas abaixo.

## 3. Linhas do coordenador (exatas, âncoras conferidas no worktree)

**Caminho canônico** (rotas via `Routes(svc)`; transport via attach com `router=nil`). NÃO passar router≠nil ao attach se fizer o item 2 (rotas duplicadas).

1. `go/internal/connectors/routes.go:18` — após `WhatsApp *WhatsAppEngineAdapter`:
   ```go
   WhatsAppAgent *WhatsAppAgentService
   ```
2. `go/internal/connectors/routes.go:61` — trocar o fim
   `}, append(whatsappCapsExtraRoutes(svc.WhatsApp), WhatsAppStatusRoutes(svc.WhatsApp)...)...)`
   por
   `}, append(whatsappCapsExtraRoutes(svc.WhatsApp), WhatsAppAgentRoutes(svc.WhatsAppAgent), WhatsAppStatusRoutes(svc.WhatsApp)...)...)`.
3. `go/internal/daemon/daemon.go` — `newConnectors` é função livre (sem receiver, :918 `func newConnectors(userData string)`), então o resolver de agentes entra por parâmetro:
   - :918 trocar a assinatura para `func newConnectors(userData string, agentName func(ctx context.Context, id string) (string, bool)) (*connectors.Service, error)`;
   - :236 trocar `newConnectors(userData)` por `newConnectors(userData, func(ctx context.Context, id string) (string, bool) { raws, err := d.sqlStore.ListAgents(ctx); if err != nil { return "", false }; for _, raw := range raws { var row struct{ ID string \`json:"id"\`; Name string \`json:"name"\` }; if err := json.Unmarshal(raw, &row); err == nil && row.ID == id { return row.Name, true } }; return "", false })` (`encoding/json` já importado em daemon.go);
   - dentro de `newConnectors`, logo após o bloco do `svc.Messaging.Load` (:319-321) e antes do comentário `// Re-learn the Slack bot id...`:
   ```go
   svc.WhatsAppAgent = connectors.NewWhatsAppAgentService(connectors.WhatsAppAgentOptions{
       Driver:      connectors.NewWhatsAppAgentHTTPProbe("", nil),
       Credentials: svc.Messaging.CredentialStore,
       AgentName:   agentName,
       Logf:        nil,
   })
   if err := svc.WhatsAppAgent.Load(context.Background()); err != nil {
       // newConnectors has no logger; surface via the returned service log if wired later.
       _ = err
   }
   ```
   (Logf: `newConnectors` não tem logger — se o coordenador preferir, ligar `Logf` depois via campo não exportado não dá; alternativa: manter nil e logar o erro de Load no chamador. O loop do transport usa `svc.logf2` como fallback quando `opts.Logf` é nil.)
4. `go/internal/daemon/daemon.go` — campo no struct `Daemon`, após :77 (`whatsAppEngine *connectors.WhatsAppEngine`):
   ```go
   // whatsAppAgentTransport polls the WhatsApp Agent Cloud API; nil until wired in New.
   whatsAppAgentTransport *connectors.WhatsAppAgentTransportManager
   ```
5. `go/internal/daemon/daemon.go` — em `New()`, bloco `if d.connectors != nil`, após o fechamento do `TurnInterrupt` (:714-716) e antes do comentário `// WhatsApp engine:` (:717):
   ```go
   // WhatsApp Agent (Cloud API): polling transport over the same
   // turn runner. Announce only with the transport live (real
   // probe was wired in newConnectors above).
   announcedWA, mgrWA := connectors.WithWhatsAppAgentTransport(d.ctx, nil, d.connectors.WhatsAppAgent, connectors.WhatsAppAgentTransportOptions{
       Runner: d.connectors.Messaging.TurnRunner,
       Logf:   d.logf,
   })
   if mgrWA != nil {
       d.whatsAppAgentTransport = mgrWA
   }
   d.router.WithWhatsAppAgentCapabilities(len(announcedWA) > 0)
   if len(announcedWA) > 0 {
       d.logf("daemon: whatsapp-agent transport live: %v", announcedWA)
   }
   ```
6. `go/internal/daemon/daemon.go` — em `Close()`, antes de `if d.cancel != nil {` (:895):
   ```go
   if d.whatsAppAgentTransport != nil {
       d.whatsAppAgentTransport.Stop()
   }
   ```
   (O cancel do `d.ctx` logo abaixo também pararia os loops; o Stop explícito só garante a espera.)
7. Novo arquivo `go/internal/teamapi/whatsapp_agent_caps.go` (espelhar `whatsapp_caps.go`):
   ```go
   package teamapi

   const WhatsAppAgentCapability = "whatsapp-agent-connector-v1"

   var whatsAppAgentRouteRefs = []RouteRef{
       {Method: "POST", Path: "/v1/admin/connectors/whatsapp-agent/overview"},
       {Method: "POST", Path: "/v1/admin/connectors/whatsapp-agent/connect"},
       {Method: "POST", Path: "/v1/admin/connectors/whatsapp-agent/disconnect"},
   }

   // WithWhatsAppAgentCapabilities declares the manifest def
   // (unannounced) and announces only when announce=true — the
   // daemon passes whether the Cloud API polling transport is live
   // (connectors.WithWhatsAppAgentTransport) with a real probe.
   func (r *Router) WithWhatsAppAgentCapabilities(announce bool) []string {
       r.mu.Lock()
       defer r.mu.Unlock()
       r.ensureCapabilityDefLocked(WhatsAppAgentCapability, whatsAppAgentRouteRefs)
       if !announce {
           return nil
       }
       r.setAnnouncedLocked(WhatsAppAgentCapability)
       return []string{WhatsAppAgentCapability}
   }
   ```
   Seminário: anunciar **só** com probe real (item 3 usa `NewWhatsAppAgentHTTPProbe`) **e** transport vivo (item 5). Sem isso, def declarada e capability não anunciada — rotas respondem honesto mesmo assim.

## 4. Testes escritos e executados

Comandos (worktree real, PC; GOMAXPROCS=4):
```sh
cd go
gofmt -w internal/connectors/whatsapp_agent_transport.go internal/connectors/whatsapp_agent_transport_test.go  # limpo (gofmt -l vazio)
GOMAXPROCS=4 go build ./internal/connectors   # build:0
GOMAXPROCS=4 go vet ./internal/connectors     # vet:0
GOMAXPROCS=4 go test ./internal/connectors -run 'WhatsAppAgentTransport|TestWithWhatsAppAgentTransport|TestWhatsAppAgentMessageEvent' -count=1
# ok  github.com/Deivisan/OpenBot-Server/go/internal/connectors 0.122s
GOMAXPROCS=4 go test -race ./internal/connectors -run 'WhatsAppAgent|TestWithWhatsAppAgentTransport' -count=1
# ok  1.187s — inclui os testes da lane whatsapp_agent (probe/connect/limit/rotas), todos PASS
```
Nota de ambiente: numa primeira rodada o build falhou por arquivo untracked de outra lane (`internal/mcp/uiblock_transport.go`, campo/método `logf` duplicado) — verifiquei então em cópia isolada HEAD (`git archive`) com os meus 2 arquivos (build/vet/test verdes lá também) e, na rodada final, o worktree real já compilava e passou direto. Nada de outra lane foi tocado.

Cobertura dos testes: decode da página + 8 classes de erro HTTP (401/190/400+100/409/1752041/429/500/malformada) com assert de Bearer/query/offset e token ausente nos erros; Probe (offset/204/refused/unreachable); tabela de backoff Bun; filtros de evento (reaction/bad-ts/>24h/borda 24h/vazio/mídia) + nomes de mídia (voz/imagem) + dedup; SendText/MarkRead (paths, corpos, refused sem vazar token); polling ponta-a-ponta (1ª poll sem offset timeout=0 → 2ª timeout=25 offset=8; dedup de replay; mídia→texto "cat.jpg"; 2 replies postados; 2 mark-reads; estado `connected`; offset/owner persistidos nas chaves Bun); backoff com cap (waits 20ms→25ms gravados) + estado `reconnecting`; invalid_token para e não ressuscita; replaced→rate-limited→connected com waits 7ms/9ms; busy→texto busy e sem-orquestrador→texto no-agent sem chamar runner; cap de 5 loops com 6 conexões; gating do attach (sem runner/sem svc → `nil,nil`; vivo → anunciou; Stop desliga `Live()`; manager nil inerte).

## 5. Rascunho de entrada para `docs/go-migration-prompt.md` (Progresso)

> whatsapp-agent-connector-v1 (L6): transport Cloud API em `connectors/whatsapp_agent_transport.go` — polling `GET /agent/v1/updates` (Bearer, long-poll 25s, página 100) por conexão com backoff Bun (reconnecting/replaced/rate-limited/invalid_token), dedup `<from>:<id>`, filtro 24h, entrega ao TurnRunner do Registry com reply via `POST /agent/v1/messages`, estado `connected` honesto no overview e offset/owner persistidos nas credenciais; attach `WithWhatsAppAgentTransport` só anuncia com transport vivo. Fiação no daemon + manifest `teamapi` registradas em `docs/lanes/whatsapp_agent_transport.md` (linhas do coordenador); mídia inbound entra como nomes (download/media e menus de aprovação são follow-ups sem produtor ainda).

## 6. Riscos/divergências honestas

- **Sem download de mídia e sem menus de aprovação**: uma foto sem caption vira o turno com o nome do arquivo; um "1" de aprovação vira mensagem comum ao agente. Ambos documentados no header do arquivo; nenhum dos dois fabrica produtor.
- **Turno síncrono no goroutine do poll**: como os outros transports do host, uma página grande serializa turnos do mesmo loop (Bun também entrega em ordem no #receive, mas com threads.receive assíncrono por link). Turno travado trava o poll daquela conexão — aceitável nesta fatia, registrar se virar gargalo.
- **Rescan de 1s** para ligar loops de conexões criadas pós-boot (Connect não chama o transport — não posso editar o handler): latência de até ~1s até a 1ª poll de uma conexão nova; em troca, disconnect/reconnect são percebidos sem tocar no serviço.
- **Persistência de offset read-modify-write**: `SaveCredentials` sobrescreve o registro inteiro; o transport relê e confere o token antes de gravar, mas um Connect simultâneo com o mesmo token ainda pode disputar a janela (mesmo risco já existente no serviço). Pior caso: offset volta 1 página e o dedup em memória cobre o replay no mesmo processo.
- **Estado `rate_limited`/`error` sem `retryAt` no overview**: o contrato tem `retryAt` nullable; o serviço da lane anterior não o projeta a partir de `conn.state` (não editei esse arquivo) — fica `null`. Follow-up de 1 campo se o coordenador quiser.
- **Anúncio**: esta lane NÃO anuncia nada por si (manifest é do coordenador). Com as linhas da §3 aplicadas e probe real, o anúncio fica correto; sem o item 5/7, as rotas servem e o estado sobe para `connected`, mas a capability continua não anunciada — comportamento honesto, só incompleto até o coordenador ligar.
