---
lane: debug_gateway
status: done
model: Muse Ember 1.1 Free
session: unknown
host: phone
updated: 2026-12-09T23:52:33-03:00
---

# Lane debug_gateway — gateway de debug Camada 1 (control socket)

## Início (2026-12-09)

- Host detectado: `phone` (`/sys/class/thermal` existe; worktree
  `~/Projetos/.wt/server-go`). Modo write-only: sem `go build/vet/test`,
  só `gofmt -w/-l`. Compilação/teste = orquestrador no PC.
- Prefixo único: `go/internal/host/debug_*` + este relatório. Nenhum arquivo
  compartilhado (`daemon.go`, `routes.go`, `go.mod`, `host.go`) será editado.
- Fontes lidas: `AGENTS.md`; `docs/next-session.md` § "Gateway de debug"
  (B3/B2); `docs/bugs-current.md` (B2/B3, instrumentação TEMPORÁRIA a remover
  depois); `go/internal/host/host.go` (`Handler()` linhas 291-315: mapa de
  rotas + 405 global; `writeJSON` linha 281); `monitor.go` (pacote host);
  `go/internal/teamapi/roles.go` + `teamapi.go:95` (`PeerContext{SessionID,
  MemberID, Protocol int, Capabilities, Role}`); `go/internal/remote/remote.go`
  (`peerState{peerID, sessionID, membershipID, role, caps, nextSeq}` linhas
  75-91); `peer.go` (`peerProtocol = 10` linha 21; claims crus x expandidos via
  `teamapi.ExpandV10Claims` linhas 52-59, cache em `peerState.caps`);
  `events.go` (`sendEvent` atribui `seq` por peer e loga `evt seq=… type=…
  bytes=…` linhas 95-118 — origem futura do ring buffer);
  `teamapi.go:387` (`Router.Capabilities()` = set anunciado ao vivo);
  `turns/agent_events_final_producer.go:391` (`AgentEventsFinalActiveTurns()`
  → `AgentID/ThreadID/TurnID`, linhas 408-413).
- Skills carregadas: `golang-how-to`, `golang-error-handling`,
  `golang-testing`, `golang-structs-interfaces`.

## Decisões de desenho (antes de codar)

- `DebugProvider` (interface no consumidor, `package host`, só stdlib):
  `PeerDebug() PeerInfo`, `CapabilitiesDebug() []string`,
  `EventsDebug(since, limit int) []EventEntry`, `TurnsDebug() TurnsInfo`.
  Tipos locais com tags JSON camelCase (`peerId`, `sessionId`, `protocol`,
  `capsRaw`, `capsExpanded`, `seq`, `type`, `bytes`, `itemType`, `agentId`,
  `threadId`, `turnId`, `active`, `lastStatus`, `lastTurnId`), sem
  `omitempty` (debug honesto: campo vazio aparece vazio).
- `Protocol string` em `PeerInfo` (contrato da tarefa) embora
  `teamapi.PeerContext.Protocol`/`peerProtocol` sejam `int` (10): o
  coordenador formata (`strconv.Itoa`) ao implementar o provider real.
- Rotas em `DebugRoutes(p) map[string]http.HandlerFunc` +
  `AttachDebug(mux, p)` (registra o mesmo mapa num `*http.ServeMux`):
  `GET /v1/debug/peer|caps|events|turns` → JSON `{ok:true, peer|capabilities|
  events|turns:…}`. Método errado → 405 (+ `Allow: GET`), provider nil →
  503 `{ok:false,error:"debug_unavailable"}` (sem produtor inventado; cheque
  de método vem antes do nil). Slices nil do provider normalizados para `[]`
  (nunca `null` no JSON).
- Query de events: `since` default 0, `limit` default 100, teto 1000;
  inválido/não-numérico cai no default, negativo de `since`→0, `limit<=0`
  →default (mesma tolerância de `handleLogs` em `host.go:251-261`).
  Contrato do provider: entradas com `Seq > since`, em ordem de seq, no
  máximo `limit`. O gateway só faz parse/clamp e repassa — o filtro é do
  ring buffer real (ainda não existe em `remote`; é fiação do orquestrador).
- Capability anunciada: **nenhuma**. Isto é rota de control socket local,
  não capability de team API; nada entra em `Router.Capabilities()`.

## Marco: `debug_gateway.go` criado

- `DebugProvider` + `PeerInfo`/`EventEntry`/`ActiveTurn`/`TurnsInfo`
  (tags JSON, sem `omitempty`), `DebugRoutes(p) map[string]http.HandlerFunc`,
  `AttachDebug(mux, p)`, guard 405→503, parse/clamp de `since/limit`
  (default 100, teto 1000), normalização nil→`[]`, `writeDebugJSON`
  (marshal antes de escrever; 500 `encode_failed` defensivo).
  Só stdlib (`encoding/json`, `net/http`, `strconv`); sem imports de
  daemon/remote/turns/teamapi.
- Próximo: `debug_gateway_test.go` (fake provider, `httptest`, sem rede/sleep),
  depois `gofmt -l` e linhas do coordenador.

## Marco: `debug_gateway_test.go` criado + `gofmt` limpo

- Testes herméticos (`httptest.NewRecorder`, fake provider, sem rede/sleep):
  chaves do mapa; peer com/sem caps (nil→`[]`); capabilities cheia/vazia;
  events (defaults, `since`, `limit`, fallback não-numérico, clamp
  `-3/99999`, ring vazio, pass-through de `seq/type/bytes/itemType`);
  turns ativos/vazio; provider nil → 503 nas 4 rotas; POST/PUT/DELETE →
  405 + `Allow: GET` (e POST+nil → 405); `AttachDebug` via mux + mux nil.
- `gofmt -w` nos dois arquivos; `gofmt -l` nos dois → **saída vazia** (limpo).
- **Não compilado/testado nesta lane** (phone write-only, proibido
  `go build/vet/test`): revisão estática manual linha a linha contra
  `host.go`/`monitor_test.go` (identificadores novos sem colisão no pacote:
  `fakeDebugProvider`, `debugDo`, `debugDecode`, `TestDebug*`).

## Linhas exatas do coordenador (NÃO aplicadas por esta lane)

### 1. `go/internal/host/host.go` — campo + setter no `App` (após linha 28)

Âncora atual (linhas 21-29): `runtimeMu`/`runtime` terminam o struct.
Depois do campo `runtime` (linha 28), adicionar, espelhando
`SetRuntime`/`runtimeStatus` (linhas 45-62):

```go
	debugMu       sync.RWMutex
	debugProvider DebugProvider
```

E após `runtimeStatus()` (linha 62), antes de `New` (linha 65):

```go
// SetDebugProvider installs the debug-gateway live-state source
// (nil = debug routes answer 503). Called once, before serving.
func (a *App) SetDebugProvider(p DebugProvider) {
	a.debugMu.Lock()
	a.debugProvider = p
	a.debugMu.Unlock()
}

func (a *App) debugProviderNow() DebugProvider {
	a.debugMu.RLock()
	p := a.debugProvider
	a.debugMu.RUnlock()
	return p
}
```

### 2. `go/internal/host/host.go` — fundir rotas no `Handler()` (linhas 291-299)

Âncora atual:

```go
	routes := map[string]http.HandlerFunc{
		"/v1/status":  a.handleStatus,
		"/v1/health":  a.handleHealth,
		"/v1/metrics": a.handleMetrics,
		"/v1/models":  a.handleModels,
		"/v1/logs":    a.handleLogs,
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
```

Inserir entre o `}` do mapa (linha 298) e o `return` (linha 299):

```go
	for path, handler := range DebugRoutes(a.debugProviderNow()) {
		routes[path] = handler
	}
```

Sem import novo (mesmo pacote `host`). Efeito colateral conhecido e
aceitável: o `Handler()` já barra método errado com texto puro
`error=method_not_allowed` (linhas 307-312) antes do handler de debug;
o 405 JSON/`Allow` do gateway vale para uso direto/`AttachDebug`.
Alternativa (não misturar as duas): trocar o `Handler()` por
`http.ServeMux` e registrar com `AttachDebug(mux, provider)`.

### 3. `go/internal/daemon/daemon.go` — acessor do provider real

Import novo no bloco (linhas 31-46 atuais), junto dos demais
`internal/...`: `"github.com/Deivisan/OpenBot-Server/go/internal/host"`
(ordem alfabética: depois de `files`, antes de `ingress`) e
`"strconv"` se o provider formatar o protocolo nele (decisão do item 5).

Âncora: logo após `RemoteStatus()` (linhas 164-169). Sugerido — o corpo
é do orquestrador (precisa das peças faltantes do item 5):

```go
// DebugProvider builds the control-socket debug gateway surface
// (host.DebugProvider) from the live router, bridge and turn driver.
func (d *Daemon) DebugProvider() host.DebugProvider {
	return &debugProvider{d: d} // tipo novo, arquivo novo do coordenador
}
```

### 4. `go/cmd/openbot-go-hostd/main.go` — registrar antes de servir

`host` já importado (linha 29). Âncora: logo após o fechamento do
`app.SetRuntime(...)` (linha 207, `})`) e antes do log de capabilities
(linha 208):

```go
	app.SetDebugProvider(d.DebugProvider())
```

Opcional: acrescentar as 4 rotas à string `Routes:` do `usage`
(linha 48) para o `--help` ficar completo.

### 5. Peças que o provider real ainda precisa (produtor inexistente hoje)

Nada disto foi inventado nesta lane; sem elas o provider honesto
devolve zero/vazio (ou o coordenador mantém `SetDebugProvider` sem
chamada → 503):

1. **Eventos (ring)**: não existe ring buffer. `sendEvent`
   (`remote/events.go:95-119`) já calcula `seq`, `len(raw)` e
   `payload["type"]` e os descarta (só loga 5 tipos). O coordenador
   adiciona o ring no `Glue`/`sendEvent` gravando
   `{Seq, Type, Bytes: len(raw), ItemType: payload["itemType"]}` e
   expõe o filtro `seq > since` (contrato de `EventsDebug`).
   Decisão em aberto: `seq` é **por peer** (`peerState.nextSeq`,
   `remote.go:90`) e `EventEntry` não tem `peerId` — ring do último
   peer autenticado ou ring global mesclado? Documentar na fiação.
2. **Peer cru**: `peerContext` (`remote/peer.go:52-68`) recebe
   `Payload.Capabilities`/`Absent` crus mas guarda só o **expandido**
   em `peerState.caps` (linha 63). `CapsRaw` exige guardar também a
   lista crua (+ absent) no `peerState` ao reivindicar. `Protocol`
   (`peerProtocol = 10`, `remote/peer.go:21`, int) → `strconv.Itoa`.
   Não há snapshot exportado do `Glue`: criar um (ex.:
   `Glue.LastPeerDebug()`), nil-safe quando `remoteGlue == nil`
   (conta não assinada, `daemon.go:1185`).
3. **Turnos**: ativos já existem —
   `Driver.AgentEventsFinalActiveTurns()` (`turns/
   agent_events_final_producer.go:391`, linhas `{AgentID, ThreadID,
   TurnID}` 408-413). **Não existe** accessor de "último turno
   terminado": `NoteAgentEventsFinalTurnFinished` (linha 331) só
   mantém `failedTurns`. O coordenador grava `(status, rec.id)` no
   `finishTurn` (`turns/turns.go:~860`, junto de
   `NoteAgentEventsFinalTurnFinished`) ou aceita `LastStatus=""`
   honesto até lá.
4. **Capabilities**: pronto — `d.router.Capabilities()`
   (`teamapi/teamapi.go:387`), o mesmo set logado em `main.go:208`.

## Testes: escritos, NÃO executados (phone)

- Escritos: `TestDebugRoutesKeys`, `TestDebugPeer` (com/sem caps),
  `TestDebugCapabilities` (cheia/vazia), `TestDebugEvents` (7 casos +
  pass-through de campos), `TestDebugTurns` (ativos/vazio),
  `TestDebugNilProvider` (503 ×4), `TestDebugMethodNotAllowed`
  (405 ×12 + precedência método>nil), `TestAttachDebug`.
- Executado: apenas `gofmt -w` + `gofmt -l` (vazio). Por regra da lane
  celular: sem `go build/vet/test`.
- Comando para o orquestrador no PC (a partir de `go/`):

```sh
GOMAXPROCS=4 go test ./internal/host/ -run 'TestDebug|TestAttachDebug' -count=1 -v
GOMAXPROCS=4 go vet ./internal/host/
```

## Capability anunciada?

**Não.** Rotas de control socket local (`/run/openbot-headless/
control.sock`), sem entrada em `Router.Capabilities()`, sem codec.
Anunciar capability de team API exigiria rota + produtor + teste
no router — fora do escopo e sem produtor real hoje (item 5).

## Riscos / divergências honestas

- Testes nunca rodaram: erro de compilação só aparece no gate do
  orquestrador. Mitigação feita: revisão estática completa + `gofmt`.
  Pontos de atenção na primeira compilação: sintaxe do genérico
  `debugDecode[struct{...}]` e literais `[]string{}`/`[]ActiveTurn{}`
  nos testes (ambos stdlib/Go 1.26 do `go.mod`).
- `Protocol string` (tarefa) vs `int` no resto do código
  (`teamapi.PeerContext.Protocol`, `peerProtocol`): divergência
  assumida e documentada no tipo; o provider formata.
- Provider typed-nil (`(*T)(nil)` como interface) furaria o cheque
  `p == nil` e panics nas chamadas — documentado em `debugGuard`;
  usar `DebugRoutes(nil)`/não chamar `SetDebugProvider`.
- `since` é `seq > since` (polling "o que veio depois do último que
  vi"); se o orquestrador preferir `>=`, é 1 linha no provider dele,
  não no gateway.
- `w.Write` com erro descartado em `writeDebugJSON`: escrita é o
  último passo (não há handling possível), mesmo padrão do
  `writeJSON` existente em `host.go:286`.
- Nome `EventsDebug(since, limit int)`: tipos inferidos da tarefa
  ("since, limit" sem tipos); se o coordenador esperava outro
  formato (ex.: `uint64`), ajustar assinatura antes da fiação.
