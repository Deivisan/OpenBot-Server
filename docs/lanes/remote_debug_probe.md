---
lane: remote_debug_probe
status: done
model: Muse Ember 1.1 Free (opencode-go/muse-ember-1.1-free)
session: ses_da2240bd0ffcwRZLVJuQ16vNcD
host: phone
updated: 2026-12-09T23:52:36-03:00
---

# Lane remote_debug_probe — sonda de debug do bridge (Camada 1, B3)

Prefixo único: `go/internal/remote/debug_probe*.go`. Nenhum arquivo
compartilhado foi editado (`daemon.go`, `remote.go`, `events.go`,
`peer.go`, `auth.go`, `go.mod` intocados — só leitura). Fiação =
linhas do coordenador abaixo, **não aplicadas** por esta lane.

## Ambiente detectado

- `nproc` = 8, mas `/sys/class/thermal` existe → **phone** (POCO X7 Pro),
  térmico 35,4–35,5 °C. Worktree `~/Projetos/.wt/server-go`, `go 1.26.0`.
- Modo phone = **write-only**: só `gofmt -w/-l` nos arquivos criados.
  **Não** rodei `go build`/`go vet`/`go test` (proibido nesta lane; é do
  orquestrador no PC). Nenhum artefato em `/tmp`.
- Skills carregadas: `golang-how-to`, `golang-concurrency` (mutex,
  seção crítica curta, sort fora do lock, zero goroutines na sonda),
  `golang-testing` (table-driven com subtests nomeados, `t.Parallel`
  onde independe, concorrência com `sync.WaitGroup` pensada para
  `-race`, sem `sleep`), `golang-safety` (cópias defensivas com
  `slices.Clone`, zero-value utilizável, receptores nil-safe).

## Leituras (semântica real, sem inventar)

- `go/internal/remote/remote.go:72-91` — `peerState{caps, sessionID,
  nextSeq, authenticated...}` sob `Glue.mu`; `Glue.peers` em
  `remote.go:141-142`; `NewGlue` em `remote.go:162-196`.
- `go/internal/remote/events.go:95-119` — `sendEvent(peerID, payload)`:
  pega `seq := p.nextSeq`, marshala via `webrtc.MarshalEvent`, já
  extrai `payload["type"]` e `len(raw)` no bloco temporário
  `evt seq=…` (linhas 110-117). É o **único funil** de frames de
  evento: todos os produtores chamam `sendEvent` (`events.go:42,86`,
  `agent_events_apply_frame.go:35`, `sync_transport_barrier.go:150`,
  `sync_transport.go:357`). Único outro `Send` no `ChannelEvents` é
  `sendEventReset` (`events.go:140`). `itemType` sai de
  `payload["itemType"]` no mesmo ponto, já pós-projeção por peer (o
  fan-out de `conversation-delta` projeta/remove o campo por peer
  antes — `conversation_delta_fanout.go:18-19`). A sonda só registra.
- `go/internal/remote/peer.go:45-85` — `peerContext(peerID, req)`: único
  lugar onde claims mudam. `hasClaims` (l.46) distingue "veio lista
  nova" de "reusa cache"; expansão V10 em l.53-59
  (`teamapi.ExpandV10Claims(claimed, absent)`, só com o marker
  `capability-baseline-v1`); cache `p.caps = claimed` (expandido) em
  l.63. **Crus** = `req.Payload.Capabilities` como veio; **expandidos**
  = `claimed` depois da expansão. `protocol` = `peerProtocol`
  (`peer.go:21`, constante 10 — o phone não manda protocolo por
  request); o campo da sonda é `string` por spec.
- `go/internal/teamapi/roles.go` **não** define `PeerContext` (ele mora
  em `teamapi.go:95-105`). A sonda não importa `teamapi` nem `turns`
  (só stdlib: `cmp`, `slices`, `sync`).
- `go/internal/remote/peer_caps_test.go:20-65` — padrão do package
  (`package remote`, sem testify, `slices.Contains`). A sonda é pura:
  sem fake, rede ou `TempDir`.
- `docs/next-session.md:45-51` (Camada 1) e `docs/bugs-current.md:91-104`
  (B3): `GET /v1/debug/peer` (claims crus+expandidos, protocolo,
  sessão), `GET /v1/debug/events?since=&limit=` (ring
  type/seq/bytes/itemType). Esta lane entrega **só o componente puro**;
  as rotas do control socket são do orquestrador.

## Arquivos criados

1. `go/internal/remote/debug_probe.go` — `DebugProbe` thread-safe:
   ring buffer mutex dos últimos N eventos (`Record`,
   `EventsSince(since, limit)` ordenado por seq, teto de 200,
   `since` estrito `Seq > since`), snapshot do último peer
   (`SetPeer`/`Peer`, cópia defensiva), tipos `ProbeEvent`/
   `PeerSnapshot` com tags JSON do dump local. Receptores nil-safe e
   zero-value utilizável (lazy-init p/ 256).
2. `go/internal/remote/debug_probe_test.go` — testes herméticos
   (stdlib apenas): capacidade/default do ring, zero-value e
   nil-receiver, since/limit table-driven (incl. ordem estável com
   seq repetido e teto de 200 nas variantes `>200`/`0`/negativo),
   cópia defensiva de eventos e de claims (mutação de entrada e de
   saída), armazenamento verbatim (sem derivar expandido de cru —
   teste com expandido *menor* que o cru), concorrência
   writers+readers com `WaitGroup` (sem sleep; segura para `-race`).
3. `docs/lanes/remote_debug_probe.md` — este relatório.

## Implementado vs. adiado/bloqueado

- **Implementado:** o componente puro inteiro da spec (ring capado,
  `EventsSince` com cursor/limite/teto, `SetPeer`/`Peer` defensivos,
  nil-safety). `gofmt -w` aplicado e `gofmt -l` limpo nos dois `.go`
  (parse OK — o `gofmt` rejeitaria erro de sintaxe).
- **Não executado (phone):** `go build`/`go vet`/`go test` — proibido
  no celular por esta lane. O orquestrador roda focado:
  `GOMAXPROCS=? go test ./internal/remote/ -run DebugProbe -race -count=1`
  (PC) e depois o gate completo. Teste nunca rodado aqui é rascunho
  até o PC confirmar — registrado honestamente, não maquiado.
- **Adiados (fora do prefixo):** rotas `/v1/debug/peer|events` no
  control socket, `/v1/debug/capabilities` (set anunciado ao vivo —
  outra superfície, não esta sonda) e `/v1/debug/turns`. A sonda não
  anuncia capability nenhuma: sem rota e sem produtor até a fiação.
- **Não inventa claims:** `SetPeer` guarda crus e expandidos
  exatamente como recebidos (nunca expande, nunca mescla); `Record`
  guarda o `itemType` pós-projeção que já está no payload. Se o peer
  não reivindica `conversation-delta-item-type-v1`, o dump mostrará
  `itemType:""` nos deltas e a ausência na lista — que é a resposta
  ao B3, sem a sonda fingi-la.

## Linhas exatas do coordenador (não aplicadas — só para o orquestrador)

Numeração = estado atual do worktree (2026-12-09 23:52 -03). Set A é o
recomendado (sonda nascida no `NewGlue`, zero plumbing de `Config`).

### A1. Campo no `Glue` — `go/internal/remote/remote.go`, struct `Glue` (l.128-136)

Antes:
```go
	// instanceTransfer, when set, serves the instance-transfer binary
	// REF routes (instance_binary.go).
	instanceTransfer InstanceTransferBinaryService

	b bridge
```
Depois (inserir as 3 linhas entre o campo e `b bridge`):
```go
	// debugProbe records sent events and the last peer's claims for
	// the Camada 1 debug gateway (debug_probe.go).
	debugProbe *DebugProbe

	b bridge
```

### A2. Instanciação — `go/internal/remote/remote.go`, literal em `NewGlue` (l.167-179)

Antes:
```go
	g := &Glue{
		account:  cfg.Account,
		router:   cfg.Router,
		files:    cfg.Files,
		push:     cfg.Push,
		logf:     cfg.Logf,
		peers:    make(map[string]*peerState),
```
Depois (1 linha):
```go
		debugProbe: NewDebugProbe(0),
```
(`0` = default de 256; trocar pelo tamanho que o gateway quiser.)
Setado só no construtor e nunca reatribuído → leitura sem lock é segura.

### A3. Acessor no `Glue` — `go/internal/remote/remote.go`, junto de `Status()` (l.226-239)

Depois do método `Status` (âncora: o `}` final de `Status`, antes de
`func (g *Glue) log`), inserir:
```go
// DebugProbe returns the bridge debug probe (nil-receiver safe).
func (g *Glue) DebugProbe() *DebugProbe {
	if g == nil {
		return nil
	}
	return g.debugProbe
}
```

### A4. `Record` em `sendEvent` — `go/internal/remote/events.go`, antes de l.118

Antes:
```go
	}
	_ = g.b.Send(peerID, webrtc.ChannelEvents, string(raw))
}
```
Depois (3 linhas antes do `Send`; cobre **todos** os produtores,
que funnelam para `sendEvent`):
```go
	}
	itemType, _ := payload["itemType"].(string)
	evtType, _ := payload["type"].(string)
	g.debugProbe.Record(seq, evtType, len(raw), itemType)
	_ = g.b.Send(peerID, webrtc.ChannelEvents, string(raw))
}
```
Notas: `Record` em `*DebugProbe` nil é no-op (método nil-safe), então
é seguro mesmo se A2 não for aplicado. Registra a tentativa de envio
(seq já consumido, frame já marshalado) mesmo se o `Send` falhar em
silêncio — se o gateway só deve mostrar envios confirmados, mover as
3 linhas para depois do `Send` e capturar o erro em vez de `_ =`.
`sendEventReset` (l.140) fica fora de propósito (não é evento com
payload; o formato `ProbeEvent` não tem reset).

### A5. `SetPeer` nos claims — `go/internal/remote/peer.go`, fim de `peerContext` (l.80-85)

Antes:
```go
	peer.SessionID = p.sessionID
	peer.MemberID = p.membershipID
	peer.Role = p.role
	return peer
}
```
Depois:
```go
	peer.SessionID = p.sessionID
	peer.MemberID = p.membershipID
	peer.Role = p.role
	if hasClaims {
		g.debugProbe.SetPeer(peerID, peer.SessionID, strconv.Itoa(peerProtocol), req.Payload.Capabilities, claimed)
	}
	return peer
}
```
E no import block (l.3-8) adicionar `"strconv"`:
```go
import (
	"slices"
	"strconv"
	...
)
```
Por quê aqui: é o único ponto com crus (`req.Payload.Capabilities`,
antes da expansão), expandidos (`claimed`, pós-`ExpandV10Claims`) e
sessão já preenchidos; o `if hasClaims` impede que um request sem
listas (reusa de cache, l.66-68) apague o snapshot com listas vazias.
Fora de `g.mu` (destravado em l.69) e `SetPeer` clona antes de
trancar o mutex próprio — sem deadlock e sem aliasing com o frame.
Limitação honesta: a lista `absent` do V10 **não** entra no snapshot
(o formato `PeerSnapshot` da spec não tem campo para ela); o efeito
dela aparece em `CapsExpanded`. Se o dump precisar de `absent`, é
mudança de spec/coordenador, não desta lane.

### A6 (opcional). `SetPeer` no auth — `go/internal/remote/auth.go`, `handleAuthComplete` (l.129-133)

Só se quiserem sessão visível no dump antes do primeiro RPC com
claims (senão `Peer()` zero até lá). Depois de `sessionID := p.sessionID`
(l.131) e do `g.mu.Unlock()` (l.132), inserir:
```go
	g.debugProbe.SetPeer(peerID, sessionID, strconv.Itoa(peerProtocol), nil, nil)
```
Requer `"strconv"` no import de `auth.go`. Risco: se um RPC já tiver
apresentado claims antes do auth-complete ser processado, isto
sobrescreveria com listas nil — por isso é opcional e o A5 é o dono
canônico do snapshot. Recomendação: aplicar só A5.

### A7. Leitura pelo provider do host — `go/internal/daemon/daemon.go`, junto de `RemoteStatus` (l.162-169)

Depois de `RemoteStatus` (mesmo padrão nil-safe dele), inserir:
```go
// DebugProbe returns the bridge debug probe, or nil when the bridge
// is disabled. Its methods are nil-safe, so callers may use the
// result directly.
func (d *Daemon) DebugProbe() *remote.DebugProbe {
	return d.remoteGlue.DebugProbe()
}
```
(`d.remoteGlue.DebugProbe()` sobre glue nil é seguro pelo A3.)
Uso nas rotas do control socket (coordenador, arquivo próprio):
- `GET /v1/debug/peer` → `json.Marshal(d.DebugProbe().Peer())`
  (glue desligado → probe nil → `Peer()` zero → `{"peerId":"","sessionId":"","protocol":"","capsRaw":null,"capsExpanded":null}`).
- `GET /v1/debug/events?since=&limit=` → parse honesto dos ints
  (inválido = 400), `evs := d.DebugProbe().EventsSince(since, limit)`;
  atenção: sem matches, `EventsSince` devolve `nil`, que marshalaria
  como `null` — se o endpoint quiser `[]`, normalizar com
  `if evs == nil { evs = []remote.ProbeEvent{} }` antes de codar.

### Alternativa B (sonda com dono no daemon) — só se preferirem injeção

1. `remote.go` `Config` (l.100-109): campo `DebugProbe *DebugProbe`
   (documentar "nil = cria o default no `NewGlue`").
2. `remote.go` literal (l.167): `debugProbe: cfg.DebugProbe,` — e se
   for nil, o A4/A5 nil-safe já degradam sem panic; para criar o
   default, resolver no `NewGlue` antes do literal.
3. `daemon.go:1185-1191`: `DebugProbe: remote.NewDebugProbe(0),` no
   `remote.Config{...}`.
Recomendação: **Set A** (menos linhas, menos arquivos).

## Testes escritos (não executados nesta lane — phone)

Comando para o orquestrador (PC):
```sh
cd go
GOMAXPROCS=4 go test ./internal/remote/ -run 'DebugProbe|NewDebugProbe' -count=1 -race
GOMAXPROCS=4 go vet ./internal/remote/
```
Cobertura pretendida: ring capado (explícito 3 e default 256 via
`DefaultDebugProbeCapacity`), `since` estrito, `limit` 0/negativo/
>200 → teto 200 com os mais antigos primeiro, ordenação estável com
seq repetido de peers, cópia defensiva (entrada, saída de `Peer`,
saída de `EventsSince`), verbatim crus/expandidos (incl. expandido
menor e `nil` preservado), zero-value, nil-receiver, concorrência
8 writers × 50 seqs únicos + 4 readers × 100 polls (pós-join exato:
`[1..200]` no teto, cauda `[400]`).

## Rascunho de entrada para `docs/go-migration-prompt.md` (Progresso)

> Lane `remote_debug_probe` (Camada 1/B3, phone, write-only): sonda
> pura `DebugProbe` em `go/internal/remote/debug_probe.go` — ring
> thread-safe dos últimos 256 eventos (`Record`/`EventsSince` com
> cursor `since` estrito e teto de 200) + snapshot defensivo do
> último peer (claims crus + expandidos, `SetPeer`/`Peer`), nil-safe
> e zero-value utilizável, sem rede/goroutines/imports fora da
> stdlib. Testes herméticos em `debug_probe_test.go` (escritos, não
> executados no celular — `gofmt -l` limpo; PC roda `-race` focado).
> Zero capability anunciada (sem rota/produtor até fiar). Fiação do
> coordenador especificada linha a linha em
> `docs/lanes/remote_debug_probe.md` (campo+instância no `NewGlue`,
> `Record` único em `sendEvent`, `SetPeer` guardado por `hasClaims`
> em `peerContext`, leitura nil-safe no daemon p/ as rotas
> `/v1/debug/peer|events`). Responde ao B3 assim que fiado: se o APK
> não reivindica `conversation-delta-item-type-v1`, os deltas ao vivo
> aparecem no dump com `itemType:""` e a claim ausente nas listas.

## Riscos/divergências honestas

- Testes **não rodados** (phone): risco residual de erro de
  compile/runtime que só o PC pega. Mitigação feita aqui: revisão
  manual contra a API real (`slices.SortStableFunc`, `cmp.Compare`,
  range-over-int do Go 1.26, assinaturas da spec verbatim) e
  `gofmt` (parse) limpo. Se o `-race` do orquestrador acusar algo,
  a correção é desta lane via respawn — o relatório diz onde.
- `PeerSnapshot` não carrega `absent` (ver A5) nem `memberID`/`role`
  (fora da spec): o dump responde "quais claims crus/expandidos e
  qual sessão", não "quem é o membro".
- `Record` antes do `Send` registra tentativas cujo `Send` falha em
  silêncio (o erro hoje é descartado com `_ =`); documentado em A4
  para o coordenador decidir.
- Seq é por peer no bridge, mas o ring é global (formato da spec não
  tem `peerID` por evento): com dois peers, seqs repetidos coexistem
  e a ordenação estável preserva a chegada. Para o B3 (um phone) não
  morde; com multi-peer o dump mistura — limitação conhecida, não
  corrigida fora da spec.
- `EventsSince` devolve `nil` sem matches (JSON `null`): o handler
  do gateway decide normalizar (nota em A7).
