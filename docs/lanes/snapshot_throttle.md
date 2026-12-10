---
lane: snapshot_throttle
status: done (write-only no celular; compilar/testar é do orquestrador)
model: Muse Ember 1.1 Free (opencode-go/muse-ember-1.1-free)
session: unknown (subagente; ver transcript via sessionID do orquestrador)
host: phone
updated: 2026-12-09T23:52:18-03:00
---

# Lane snapshot_throttle — B4 throttle do runtime-snapshot + B1 flicker

## Início (2026-12-09T23:51-03:00)

- Host detectado: `phone` (`/sys/class/thermal` presente, POCO X7 Pro). Modo
  write-only no celular: **proibido** `go build`/`go vet`/`go test` nesta lane;
  só `gofmt -w`/`gofmt -l` nos arquivos novos. Quem compila/testa é o
  orquestrador. Temp/artefatos: nenhum (`$HOME/.cache/openbot-debug` se precisar).
- Prefixo único: somente `go/internal/turns/snapshot_throttle.go` e
  `go/internal/turns/snapshot_throttle_test.go` (+ este relatório). NÃO toco
  `daemon.go`, `agent_events_final_producer.go`,
  `agent_events_apply_wiring.go` nem nenhum arquivo fora do prefixo — fiação é
  do orquestrador (linhas exatas no fim deste relatório).
- Skills carregadas: `golang-how-to` (orquestra), `golang-concurrency` (sem
  goroutine vazando: só estado + `sync.Mutex`), `golang-testing` (table-driven
  com subtestes nomeados, relógio fake, sem sleep), `golang-safety` (nil
  receiver/clock, zero value utilizável).

## Evidência lida

- `go/internal/turns/agent_events_final_producer.go`:
  `ObserveFinalPlanTool` (l.181-193) devolve só `bool` (mudou/não mudou o passo
  derivado); `ObserveAgentEventsFinalToolCall` (l.298-324) chama `hook()` a
  cada mudança — é o emissor do flood (~1 snapshot ~10 KB por passo, B4/B1).
  `finalPlanStepOf` (l.195-204, mesmo `package turns`) devolve
  `(current,total,ok)` — é de onde o coordenador tira o par na hora do hook.
- `go/internal/remote/agent_events_apply_wiring.go`: `SnapshotHook()` (l.197)
  → `EmitSnapshot(ctx)` (l.208) reconstrói e faz broadcast do snapshot inteiro
  a cada emit — por isso cada `hook()` custa o frame completo.
- `go/internal/turns/agent_events.go`: `SetPlan`/`AgentEventsConversationPlanStep`
  (l.165-189) derivam `(current,total)`; plano inválido (<2 passos ou todos
  completed) → `ok=false, (0,0)`.
- Fork Bun read-only (`~/Projetos/openbot-0850` @ pin `5221b9a222`):
  `turn-lifecycle.ts:4656-4674` (`#applyPlan`) emite `emitRuntimeSnapshot()`
  **somente** quando `previousStep?.current !== step?.current ||
  previousStep?.total !== step?.total`. Ou seja: a regra de paridade do Bun é
  change-only, **sem** throttle temporal. O gate temporal é mitigação Go-only
  para B4/B1; com `minInterval <= 0` o throttler reduz exatamente à regra Bun.
- `docs/bugs-current.md` B4 (l.106-109) e B1 (l.39-73); `docs/next-session.md`
  itens 1 e 4 (l.28-41). Captura `cap3`: snapshots seq 35/41/47/53 num turno
  de 4 passos; hipótese = re-render/scroll a cada `runtime-snapshot`.

## Desenho (decidido antes de codar)

- `SnapshotThrottler` = estado mínimo: último par **emitido**
  `(current,total)` + último par **visto** (pending) + `lastEmit` + mutex.
  Nada de agent/turn key (snapshot é broadcast global), nada de goroutine/
  timer (leading-edge: mudança suprimida só aparece no próximo `ShouldEmit`
  após o intervalo ou no `Flush`).
- `ShouldEmit(cur,tot)`: `true` só se par != último emitido **e**
  `now-lastEmit >= minInterval`; primeira mudança sempre `true`; repetido
  sempre `false` (paridade Bun). `minInterval <= 0` = só o gate de mudança.
- `Flush() bool`: se existir par visto != último emitido (suprimido),
  marca-o emitido (carimbando `lastEmit=now`) e devolve `true`; senão
  `false` sem tocar o relógio. Uso pretendido: turn-completed reconcilia o
  estado com o snapshot final que o daemon já emite incondicionalmente.
- `Reset()`: limpa emitido/visto/`lastEmit`; próximo `ShouldEmit` é
  "primeira mudança" de novo.
- Nil-safety (fail-open, documentado): receiver nil → `ShouldEmit`/`Flush`
  `true`, `Reset` no-op (throttler ausente = comportamento de hoje: hook
  sempre dispara na mudança); clock nil → `time.Now`; zero value utilizável
  (change-only). Concorrência: config imutável (`minInterval`/`clock`) lida
  sem lock; estado mutável sob `sync.Mutex`; clock chamado **fora** do lock.

## Marcos

- [x] Leitura + desenho (acima).
- [x] `go/internal/turns/snapshot_throttle.go` — tipo + construtor +
      `ShouldEmit`/`Flush`/`Reset`, mutex, sem goroutine/timer/rede/hook.
- [x] `go/internal/turns/snapshot_throttle_test.go` — clock fake, table-driven.
- [x] `gofmt -w` aplicado; `gofmt -l` nos dois arquivos: **vazio (limpo)**.
      Nenhum `go build`/`vet`/`test` rodado (proibido no celular).
- [x] Linhas exatas do coordenador (daemon + hook + flush) — seção final.

## Não feito / fora de escopo

- Nenhuma fiação aplicada (daemon/producer intocados, por instrução).
- Nenhum teste executado (celular write-only): testes escritos para o
  orquestrador rodar no PC (`go test ./internal/turns/... -run SnapshotThrottler`).
- Nenhuma capability anunciada/alterada por esta lane (não há rota nova).

## Arquivos criados

1. `go/internal/turns/snapshot_throttle.go` — `SnapshotThrottler` puro e
   injetável: `NewSnapshotThrottler(minInterval, clock)`, `ShouldEmit(cur,tot)`,
   `Flush() bool`, `Reset()`; mutex, sem goroutine/timer/rede/chamada ao hook;
   cabeçalho documenta a regra Bun de paridade e o gate temporal Go-only.
2. `go/internal/turns/snapshot_throttle_test.go` — testes herméticos
   table-driven com clock fake (mutex, sem sleep): mudança emite, repetido
   suprime, intervalo segura (incl. fronteira exata), `Flush` força, `Reset`
   limpa, relógio para trás, nil-clock/zero-value/nil-receiver, concorrência.
3. `docs/lanes/snapshot_throttle.md` — este relatório.

## Implementado vs. adiado/bloqueado

- **Implementado:** o componente completo pedido (tipo, construtor com a
  assinatura exata, `ShouldEmit` com as três regras — mudou + intervalo →
  emite; primeira sempre; repetido nunca — `Flush()`/`Reset()`, nil-safety
  fail-open e zero-value utilizável) + testes dos cinco cenários nomeados.
- **Adiado por desenho (não é bloqueio):** a fiação (`hook()` gateado +
  instanciação no daemon) — arquivos do orquestrador, linhas exatas abaixo.
  Segundo site candidato não coberto: `WrapAgentEventsApplyToolCallSink`
  (`agent_events_apply_sink.go:89-91`, feed bare/testes) também chama
  `onPlanChange()` sem throttle; o caminho de produção do daemon é o
  `ObserveAgentEventsFinalToolCall` (gateado pela linha A3). Gatear o wrapper
  exigiria parâmetro novo na assinatura — fica para o orquestrador se quiser.
- **Evidência do flood (fork imutável):** sem mudança aqui o host emite 1
  `runtime-snapshot` (~10 KB) por mudança de passo via `hook()` →
  `EmitSnapshot` (broadcast do snapshot inteiro). O gate de mudança já existe
  no Go (`ObserveFinalPlanTool`); o que faltava era o teto temporal.

## Linhas exatas do coordenador (NÃO aplicadas por esta lane)

Âncoras conferidas no worktree em 2026-12-09. `daemon.go` já importa `time`
(l.27) e `turns` — a linha B1 compila como está.

### A. `go/internal/turns/agent_events_final_producer.go`

**A1 — campo no estado** (l.208-214, depois de `snapshotHook func()`):

```diff
 type agentEventsFinalState struct {
 	mu           sync.Mutex
 	snapshotHook func()
+	snapshotThrottle *SnapshotThrottler
 	planLive     bool
```

**A2 — attach/getter/flush** (inserir após `AttachAgentEventsFinalSnapshotHook`,
que termina na l.248, antes de `agentEventsFinalSnapshotHook` na l.250):

```go
// AttachAgentEventsFinalSnapshotThrottle registers the
// runtime-snapshot throttler consulted by
// ObserveAgentEventsFinalToolCall. Nil detaches (fail-open:
// ShouldEmit on a nil throttler returns true, today's behavior).
func (d *Driver) AttachAgentEventsFinalSnapshotThrottle(t *SnapshotThrottler) {
	if d == nil {
		return
	}
	st := d.agentEventsFinalState()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.snapshotThrottle = t
}

func (d *Driver) snapshotThrottle() *SnapshotThrottler {
	if d == nil {
		return nil
	}
	st := d.agentEventsFinalState()
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.snapshotThrottle
}

// FlushAgentEventsFinalSnapshotThrottle marks any
// throttler-suppressed plan-step change as emitted (true when one
// was pending), so throttler state agrees with the
// turn-completed snapshot the daemon emits unconditionally.
func (d *Driver) FlushAgentEventsFinalSnapshotThrottle() bool {
	if d == nil {
		return false
	}
	return d.snapshotThrottle().Flush()
}
```

**A3 — gate no hook** (substituir l.307-311 em `ObserveAgentEventsFinalToolCall`):

ANTES:
```go
	if tracker.ObserveFinalPlanTool(rec.agentID, rec.threadID, rec.id, upd) && !rec.quiet {
		if hook := d.agentEventsFinalSnapshotHook(); hook != nil {
			hook()
		}
	}
```
DEPOIS:
```go
	if tracker.ObserveFinalPlanTool(rec.agentID, rec.threadID, rec.id, upd) && !rec.quiet {
		if hook := d.agentEventsFinalSnapshotHook(); hook != nil {
			cur, tot, _ := tracker.finalPlanStepOf(rec.agentID, rec.id)
			if d.snapshotThrottle().ShouldEmit(cur, tot) {
				hook()
			}
		}
	}
```
Notas: `finalPlanStepOf` é do mesmo pacote (l.195) e devolve `(0,0,false)`
quando o plano limpa — par `(0,0)` = passo indefinido do Bun
(`previousStep?.current`), então o `ok` pode ser ignorado como acima.
`ObserveFinalPlanTool` já é o gate de mudança; sem throttler attached o
nil-receiver fail-open preserva o comportamento atual (testes existentes
dessa lane não quebram).

### B. `go/internal/daemon/daemon.go`

**B1 — instanciar** (1 linha, após a l.726
`agentEventsApplyWiring = remote.NewAgentEventsApplyWiring(d.turns)`):

```go
	d.turns.AttachAgentEventsFinalSnapshotThrottle(turns.NewSnapshotThrottler(time.Second, time.Now))
```

`time.Second` é **sugestão inicial ajustável** (bursts de updates
`todowrite` são sub-segundo; passo visível ao usuário é ≥1s; estado final
garantido pelo flush). Medir com a captura do B1; `0` = paridade Bun pura.

**B2 — flush no turn-completed** (1 linha, bloco l.714-716 do `Emit`):

ANTES:
```go
			if ev.Type == "turn-completed" && agentEventsApplyWiring != nil {
				agentEventsApplyWiring.EmitSnapshot(d.ctx)
			}
```
DEPOIS:
```go
			if ev.Type == "turn-completed" && agentEventsApplyWiring != nil {
				d.turns.FlushAgentEventsFinalSnapshotThrottle()
				agentEventsApplyWiring.EmitSnapshot(d.ctx)
			}
```
⚠️ Manter o `EmitSnapshot` **incondicional**: não gatear no retorno do
`Flush` — o snapshot pós-turno com `activeTurns` vazio é o que o B2 espera
mesmo sem plano pendente.

## Testes escritos e executados

- **Escritos:** `TestSnapshotThrottlerShouldEmit` (10 casos table-driven
  nomeados: primeira emite; repetido suprime p/ sempre; fronteira exata do
  intervalo; zero/negativo = Bun; pending substituído; flush força; flush
  vazio não carimba; reset limpa; relógio p/ trás), 
  `TestSnapshotThrottlerNilClockZeroValueAndNilReceiver`,
  `TestSnapshotThrottlerConcurrentUse` (8 goroutines; exatamente um `Flush`
  vencedor; race-free com clock mutex-guarded e relógio parado).
- **Executados:** NENHUM — celular write-only (instrução da lane proíbe
  build/vet/test). Só `gofmt -w` + `gofmt -l` (vazio). Sugestão p/ o
  orquestrador no PC:
  `GOMAXPROCS=4 go test ./internal/turns/ -run SnapshotThrottler -count=1 -race`
  a partir de `go/`, e depois o gate completo do costumeiro.
- **Capability anunciada?** Não — nenhuma rota/capability nova; componente
  interno sem produtor de rota. Só vira comportamento quando A+B forem aplicados.

## Rascunho para docs/go-migration-prompt.md (Progresso)

> Lane `snapshot_throttle` (B4/B1, celular write-only): criado
> `go/internal/turns/snapshot_throttle.go` — `SnapshotThrottler` puro
> (mutex, sem goroutine/timer/hook) que emite `runtime-snapshot` só quando
> `(current,total)` muda **e** `minInterval` decorre (1ª mudança sempre;
> `Flush` força pendente no turn-completed; `Reset` limpa; `<=0` = paridade
> Bun `#applyPlan` change-only) + `snapshot_throttle_test.go` hermético
> (clock fake, table-driven, concorrência). `gofmt -l` limpo; testes NÃO
> rodados na lane (orquestrador roda no PC). Fiação pendente com linhas
> exatas em `docs/lanes/snapshot_throttle.md` (campo+attach em
> `agent_events_final_producer.go`, gate `ShouldEmit(cur,tot)` no `hook()`,
> instanciação `time.Second` + `Flush` no `turn-completed` em `daemon.go`).
> Sem capability nova.

## Riscos / divergências honestas

- **Divergência intencional do Bun:** o gate temporal não existe no Bun
  (#applyPlan é change-only). É mitigação Go para B4/B1; com `0` volta à
  paridade exata. Se a medição no app mostrar que o flood eram mudanças
  reais espaçadas >1s, o throttle não resolve sozinho — aí é o item 2 do B1
  (app não deveria re-renderizar por snapshot / `maintainVisibleContentPosition`).
- **Leading-edge sem timer:** mudança suprimida só sai no próximo
  `ShouldEmit` pós-intervalo ou no `Flush` do turn-completed; turno longo
  com uma única mudança suprimida pode mostrar passo velho na dynamic
  island até o próximo update do plano ou o fim do turno. Aceito no desenho
  (sem goroutine); interval curto (sugestão 1s) limita a janela.
- **Par único global:** sem chave por agente/turno (snapshot é broadcast
  global, conforme o brief). Agentes alternando passos rápido entre si
  suprimem mais que o ideal; o estado final por turno é reconciliado no flush.
- **Fail-open do nil:** throttler não-attached = comportamento de hoje
  (sem throttle silencioso). Bom p/ rollback, mas quem esquecer o attach
  não percebe perda de função — os testes da lane cobrem o componente, não
  a fiação (cabe ao orquestrador um teste de fiação se quiser).
- **`finalPlanStepOf` varre o map de planos** a cada mudança (já é o custo
  atual do `ObserveFinalPlanTool`); nenhum custo novo relevante.
- Não compilei: erro de compilação só aparece no gate do orquestrador
  (assinaturas conferidas contra o código lido; imports mínimos
  `sync`/`time` no fonte, `sync`/`sync/atomic`/`testing`/`time` no teste).
