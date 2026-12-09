---
lane: sync_barrier
status: done
model: Muse Ember 1.1 Free (muse-ember-1.1-free)
session: unknown
updated: 2026-12-09T00:00:00-03:00
---

# Lane sync_barrier — barrier drena todas as filas do sync-v1

Status: **done** (arquivos escritos + `gofmt`; sem compilar/testar/commitar,
conforme a regra da lane). Fiação em arquivo compartilhado fica como
**linhas do coordenador** abaixo — sem ela, o comportamento em produção
segue o atual (chamador-only).

## Semântica do Bun (evidência)

Fork read-only `~/Projetos/openbot-0850`, `src/main/team-api/sync-hub.ts`:

- Linhas 73-80: `ClientState` por cliente com `queue: SerialQueue` própria e
  `port.send(...)` — existe a noção de fila por cliente.
- Linhas 181-193 (`receive`, caso `sync-barrier`): agenda com `setImmediate`;
  dentro, chama `this.flush()` e só então enfileira o frame
  `sync-barrier` na fila do chamador
  (`state.queue.run(() => state.port.send({type:"sync-barrier", id}))`).
  Refreshes de todos os clientes entram nas suas filas antes do barrier do
  chamador; o barrier vai só ao chamador.
- Linhas 238-256 (`flush()`): snapshot+limpeza dos dirty sets e, para cada
  cliente (`#clients.values()`), enfileira `#refresh`/`#advance` na fila
  daquele cliente — que termina em `state.port.send(chunk)` (linhas 306-354
  e 399-443). Entrega por cliente, na ordem da sua SerialQueue.
- Linhas 211-223 (`changed()`): só marca dirty e agenda flush por microtask;
  logo é normal haver dirty pendente quando um barrier chega — é o flush do
  barrier quem entrega aos demais clientes.

## Lacuna no Go (evidência)

- `go/internal/teamapi/sync_tables.go:1422-1498` — `Flush` já devolve o mapa
  por cliente corretamente.
- `sync_tables.go:996-1008` — `Handle` no barrier usa `flushed[id]` e
  descarta `flushed[others]` (dirty drenado, versões já avançadas nos
  refreshes: o frame se perde, não só atrasa).
- `sync_tables.go:1549-1576` — `Changed/ChangedLog/ChangedAll` = mark +
  Flush (mapa completo; o daemon emite via `EmitSyncMap`).
- `go/internal/remote/sync_transport.go:282-287` — `HandleFrame` chama
  `hub.Handle` e envia só `replies` ao peer chamador.

## Arquivos criados (somente novos, prefixo `sync_barrier`)

1. `go/internal/teamapi/sync_barrier_flush.go` — `(*SyncHub).HandleBarrier`:
   mesmo flush global do `Handle`, barrier appendado por último só na slice
   do chamador, devolvendo `map[clientID][]SyncServerMessage` completo.
   `Handle` intacto (compat: só chamador). Desconhecido → `ErrSyncNotOpen`
   sem flushar (dirty preservado); tipo errado → `ErrInvalidSyncMessage`;
   fechado entre lookup e lock → mapa sem barrier ao chamador, sem erro
   (espelho do `Handle`).
2. `go/internal/remote/sync_transport_barrier.go` — `HandleBarrierMessage`
   no `SyncTransport`: type-assert opcional `syncBarrierHub` → chama o seam
   e emite cada cliente via send func (em produção `Glue.sendEvent`:
   pós-auth, sequência por peer), peers em ordem sorted, ordem por peer =
   ordem do hub, chamador exatamente uma vez (o seam já traz o barrier por
   último na slice dele; este caminho nunca chama `Handle` junto).
   Hub sem seam → fallback honesto para o comportamento atual
   (`Handle` + só chamador). Inclui `Glue.EmitSyncBarrierMap` (sorted +
   `g.sendEvent` literal, espelho do `EmitSyncMap` pré-existente).
3. `go/internal/teamapi/sync_barrier_flush_test.go` — testes do hub (abaixo).
4. `go/internal/remote/sync_transport_barrier_test.go` — testes do transport
   + Glue (abaixo).

Nada anunciado: nenhuma capability/rota nova; a lane só corrige a entrega
de frames sync já existentes. `sync-v1` segue no estado anterior de anúncio.

## Linhas do coordenador (única fiação necessária)

Arquivo: `go/internal/remote/sync_transport.go`, função
`(*SyncTransport).HandleFrame`, linhas atuais **279-282**.

Antes:

```go
	if ctx == nil {
		ctx = context.Background()
	}
	replies, handleErr := tr.hub.Handle(ctx, peerID, msg)
```

Depois (inserir as 3 linhas do `if`):

```go
	if ctx == nil {
		ctx = context.Background()
	}
	if msg.Type == "sync-barrier" {
		return tr.HandleBarrierMessage(peerID, msg, ctx)
	}
	replies, handleErr := tr.hub.Handle(ctx, peerID, msg)
```

Por que aí: nessa altura `HandleFrame` já passou pelos gates de
não-sync (l.263-266), pré-auth (l.267-270), codec inválido (l.271-274) e
claim `sync-v1` (l.275-278); `HandleBarrierMessage` recheca o claim para
chamadores diretos, sem custo. Nenhuma outra mudança: sem tocar a interface
`SyncHub` (l.41-46; o seam é detectado por type assertion), sem `daemon.go`,
sem `go.mod`. O hub real (`*teamapi.SyncHub` via `Router.WithSync`) passa a
satisfazer `syncBarrierHub` automaticamente com o método novo.

## Testes escritos (não executados; herméticos, fakes, zero rede)

`teamapi/sync_barrier_flush_test.go` (reusa `fakeSyncCollection`/
`syncSubscribe`/`markCollection` de `sync_tables_test.go`):

- `TestSyncBarrierHandleBarrierDrainsAllClients` — A e B assinam; mutação
  pendente (mark sem flush, o estado que o barrier do Bun preempta);
  barrier de B → A recebe os upserts uma vez (sem barrier), B recebe
  upserts + barrier `b1` por último; 2º barrier vazio → nada novo para A;
  mutação seguinte com barrier de A → fan-out inverte.
- `TestSyncBarrierHandleBarrierWithoutMutation` — sem dirty: mapa só com o
  chamador e só o barrier dele; tipo errado → `ErrInvalidSyncMessage`.
- `TestSyncBarrierHandleBarrierDisconnectedClient` — A desconectado:
  barrier de B serve B e omite A; barrier de A → `ErrSyncNotOpen` sem
  consumir o dirty (B recebe na sua barrier seguinte).
- `TestSyncBarrierHandleStillCallerOnly` — contrato de compat do `Handle`
  travado (só chamador) e a perda documentada sob ele.

`remote/sync_transport_barrier_test.go`:

- `TestSyncBarrierMessageFansOutToAllPeers` — fake com seam: mapa
  A=[a1,a2], B=[b1,barrier]; captura confere peers/ordem, 1 barrier só no
  chamador, `Handle` genérico com 0 chamadas (sem duplicar).
- `TestSyncBarrierMessageEmptyAndGates` — barrier vazio (só o do chamador),
  não-barrier → `handled=false` sem tocar o hub, peer sem claim → drop
  antes do seam.
- `TestSyncBarrierMessageDisconnectedPeerInMap` — peer gone no mapa não
  quebra o fan-out (em produção quem descarta é o `sendEvent`).
- `TestSyncBarrierMessageFallbackWithoutSeam` — hub velho sem seam
  (`syncFakeHub` existente): fallback caller-only, `handled=true`.
- `TestSyncBarrierGluePerPeerSequences` — Glue real sobre `fakeBridge`:
  dois peers autenticados+claimed; barrier de peer-b entrega peer-a
  `sync-changes` seq 2 e peer-b changes seq 2 + barrier seq 3 (reset=1);
  `EmitSyncBarrierMap` com peer gone descarta em silêncio e peer-a segue
  a própria sequência (3).

## Implementado vs. adiado/bloqueado

- Implementado: seam drain-all no hub + caminho de barrier no transport +
  fallback, com a semântica de filas-por-cliente do Bun preservada por peer.
- Bloqueado por regra da lane (não por falta de evidência): a linha de
  fiação em `sync_transport.go` (compartilhado) — entregue acima como
  linhas do coordenador. Sem ela a lane não tem efeito em produção.
- Não tratado (fora do objetivo): o caminho de mutação síncrona
  `Changed`+`EmitSyncMap` (já entrega na hora; o seam cobre o dirty pendente
  no instante do barrier — marks durante um flush, futuros hooks mark-only,
  e a equivalência com o `changed()` assíncrono do Bun).

## Riscos / divergências honestas

- Sem a fiação, `HandleBarrier`/`HandleBarrierMessage` são código não
  alcançado em produção (só testes chamam direto) — intencional pela regra
  de arquivos novos, mas o orquestrador precisa aplicar a linha.
- Fallback sem seam é silencioso: um hub fake/parcial reintroduz a lacuna
  sem erro. Mitigação: o hub real implementa o seam; o fallback existe para
  não quebrar fakes/carregamentos antigos.
- Dois barriers concorrentes: o primeiro drena (Flush atômico sob o lock do
  hub em `sync_tables.go`), o segundo sai vazio+barrier próprio — sem
  duplicação, espelhando uma única passada de flush no Bun.
- Ordem entre peers na emissão é sorted (determinística), não a insertion
  order do Bun; por construção do protocolo a ordem relevante é por conexão.
- Cliente fechado entre lookup e lock: mapa sem barrier ao chamador; frames
  tentados caem no descarte de peer morto/não-autenticado do `sendEvent`.
- Testes **não executados** nesta lane (regra): pontos de maior risco de
  ajuste fino na compilação são o teste Glue com dois peers autenticados em
  sequência e aridades de asserts — escopo típico de correção do
  orquestrador.

## Rascunho de entrada para `docs/go-migration-prompt.md` (Progresso)

- sync-barrier drain-all (lane `sync_barrier`): novo
  `SyncHub.HandleBarrier` devolve o flush completo por cliente (barrier só
  no chamador, por último — paridade com as filas por cliente do Bun em
  `sync-hub.ts:181-256`); novo `SyncTransport.HandleBarrierMessage` emite
  por peer via `sendEvent`. Fiação pendente de 3 linhas em
  `remote/sync_transport.go` `HandleFrame` (âncora no relatório da lane);
  `Handle` caller-only preservado por compat. Testes herméticos nos dois
  pacotes (não executados na lane; aguardando compile/test do orquestrador).
