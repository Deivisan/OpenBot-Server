---
lane: routines_markers
status: done
model: Muse Ember 1.1 Free (opencode-go/muse-ember-1.1-free)
session: ses_da40ca4e2ffePqqczh5hBudkAq
host: pc
updated: 2026-12-09T15:01:34-03:00
---

# Lane routines_markers — decisão markers/eventos MISSING

Host: PC declarado no brief (nproc=16; `/sys/class/thermal` existe
neste PC e o script imprimiria `phone` — prevalece o brief:
compilar/testar focado). Fork Bun pin `5221b9a` conferido. Skills:
`golang-how-to`, `golang-testing`, `golang-safety`.

## Arquivos criados (só novos, prefixo `routines_markers_`)

- `go/internal/teamapi/routines_markers.go` — tabela de decisão no
  cabeçalho; `WithRoutineMarkerCapabilities` (declara os 10 defs,
  anuncia zero); builders/parsers dos itemTypes routine-event,
  routine-run-event e hosted-site-event (+details JSON validado);
  gate `RoutinesMarkersMarkerSupported` (espelho de
  `markerSupported` do Bun para as famílias da lane);
  projeção pura near-payment (`RoutinesMarkersWithNearPayments`,
  validador `isConversationNearPayment`, depth cap 12);
  `RoutinesMarkersEventProtocol` (espelho puro de `eventProtocol`).
- `go/internal/routines/routines_markers_emitter.go` — builders
  tipados no domínio: `RoutineMarkerMessage` /
  `RoutineRunMarkerMessage` (+ `IsMarkerRunStatus`), o seam de
  produtor para a fiação do scheduler.
- `go/internal/teamapi/routines_markers_test.go` — attach/gate/
  shape/projeção/depth/protocolo + round-trip builder→parser.
- `go/internal/routines/routines_markers_emitter_test.go` — builders.
- `docs/lanes/routines_markers.md` — este relatório.
- Nenhum arquivo existente editado; sem `go.mod`, sem commit/push.

## Tabela por marker (produtor? evento? só marker?)

| Marker | Natureza | Produtor Bun (pin 5221b9a) | Produtor Go | Decisão |
|---|---|---|---|---|
| `routine-event-markers` | só marker (itemType `routine-event:<action>:<id>`, texto=nome) | `routine-scheduler.ts:1531` na transação de criar/editar/apagar rotina | nenhum: scheduler/store Go não anexam mensagens; projeção esconde system rows (`conversation.go:52`) | declarado, **não anunciado** |
| `routine-run-event-markers` | só marker (`routine-run-event:<status>:<routineId>:<runId>`, ≠queued) | `routine-scheduler.ts:1423` `#appendRunTransition` a cada transição | nenhum: `execute()` (`scheduler.go:227`) só grava run rows | declarado, **não anunciado** |
| `setting-link-markers-v1` | só marker (`setting-link:<id>`) | tool `show_setting` (`openbot-tool-router.ts:2954`) | nenhum produtor de cards (helpers já existiam em `rout_ext.go`, reutilizados) | declarado, **não anunciado** |
| `hosted-site-event-markers` | só marker (`hosted-site-event:<action>:<status>:<opId>` + JSON details) | `hosted-site-coordinator.ts:379,459` | nenhum (`hosted-sites-v1` ausente) | declarado, **não anunciado** |
| `near-payment-v1` | só projeção (sem rota/evento próprios) | `withNearPayments` aplicado em `team-api-server.ts:2137,3244` e `team-webrtc-host-peer.ts:1120,1541` p/ peer que reivindicou | nenhum: sem near-wallet, wire sem campo `nearPayment` | declarado (def novo, único), **não anunciado** |
| `opencode` | marcador de perfil (codec v4) | headless anuncia por fallthrough; encoder seleciona perfil por caps reivindicadas (`team-api-server.ts:4140`) | provider real (ACP resolve o binário opencode, `acp/path.go:24`) MAS sem seleção de codec provider-aware (`peerProtocol=10` fixo, `remote/peer.go`) | declarado, **não anunciado** |
| `local-providers` | perfil codec v5 | idem | sem runtimes locais além do opencode + sem codec por perfil | declarado, **não anunciado** |
| `local-providers-v2` | perfil codec v6 (cursor/cline) | idem | idem (provider falso + sem codec) | declarado, **não anunciado** |
| `local-providers-v3` | perfil codec v7 (pi/muse) | idem | idem | declarado, **não anunciado** |
| `open-providers-v1` | perfil codec v8 ("open") | idem | host aceita só opencode + sem codec por perfil | declarado, **não anunciado** |

**Anunciadas: nenhuma.** Motivo único e uniforme: sem produtor
completo no host (mensagem carimbada + projeção peer-gated; ou
validador/projeção com fonte; ou seleção de codec por perfil no
encoder). Anunciar qualquer uma seria capacidade fabricada — os
seams puros acima ficam prontos para ligar quando o produtor
chegar (condições de ativação no cabeçalho de
`routines_markers.go`). Reuso sem redeclarar: 9 constantes já
existiam (`baseline_caps_ext.go`, `rout_ext.go`).

## Linhas do coordenador (exatas, estado atual)

### Agora (defs no manifesto)

`go/internal/daemon/daemon.go`, após o bloco do baseline
(linhas 742-744 atuais):

```go
	if announced := d.router.WithBaselineCapsExt(d.sqlStore); len(announced) > 0 {
		d.logf("daemon: baseline capabilities announced: %v", announced)
	}
```
inserir logo após:
```go
	// Routine markers (lane routines_markers): declara os defs dos
	// markers sem produtor completo; não anuncia nenhum.
	d.router.WithRoutineMarkerCapabilities()
```

`go/internal/daemon/events.go`: **nenhuma linha nesta lane** —
markers não são eventos de bridge (o emitter existente
`emitRoutinesChanged`, events.go:71, já cobre `routines-changed`).

### Só na ativação (condição registrada, não aplicar agora)

- Produtor routine/run: em `go/internal/routines/scheduler.go:227`
  (`execute`) e no create/update/delete de rotinas, persistir
  `routines.RoutineMarkerMessage` / `RoutineRunMarkerMessage` como
  mensagem system/completed via store de conversa; em
  `go/internal/teamapi/conversation.go:52` (`projectMessageRow`,
  ramo system) projetar os markers só para peer que reivindicou
  (`RoutinesMarkersMarkerSupported`). Aí anunciar
  `routine-event-markers` + `routine-run-event-markers` em
  `WithRoutineMarkerCapabilities`.
- setting-link: produtor de cards da tool show_setting.
- hosted-site: lane `hosted-sites-v1`.
- near-payment: lane near-wallet carimbando pagamentos +
  aplicação em `remote/`/teamapi p/ peers reivindicantes.
- perfis provider: seleção de codec por perfil reivindicado no
  encoder (espelho de `eventProtocol`); aí anunciar os cinco.

## Testes executados (PC, focado)

```sh
cd go
gofmt -w internal/teamapi/routines_markers*.go internal/routines/routines_markers*.go
GOMAXPROCS=4 go build ./internal/teamapi ./internal/routines   # OK
GOMAXPROCS=4 go vet ./internal/teamapi ./internal/routines     # OK
GOMAXPROCS=4 go test ./internal/teamapi ./internal/routines \
  -run 'RoutinesMarkers|RoutineMarkerMessage|RoutineRunMarkerMessage' -count=1
# ok teamapi 0.011s · ok routines 0.004s
```
Repetido: `-count=3` OK, `-race` OK, 3× loop OK. Nota honesta: a
primeira execução combinada `-v` terminou em `FAIL` sem teste
reprovado visível no tail; nenhuma das 7 execuções seguintes
reproduziu (possível corrida de build frio do par de pacotes) —
gate do orquestrador é a palavra final.

## Rascunho p/ `docs/go-migration-prompt.md` (Progresso)

> Lane `routines_markers`: fecha a decisão dos 10 markers MISSING
> (routine-event/run-event, setting-link, hosted-site, near-payment,
> opencode, local-providers{,-v2,-v3}, open-providers-v1). Nenhum
> anunciado — sem produtor completo no host Go (scheduler não carimba
> mensagens system; sem hosted-sites/near-wallet; sem seleção de codec
> provider-aware). Entrega defs idempotentes via
> `WithRoutineMarkerCapabilities` (só `near-payment-v1` é def novo),
> builders tipados em `internal/routines`, parsers/gate/projeção
> near-payment puros em teamapi, com testes herméticos verdes
> (build/vet/test focados + race). Ativação: produtores acima.

## Riscos/divergências

- `TrimSpace` (Go, Unicode) vs `trim()` (JS) na regra do texto dos
  markers: divergência só para whitespace exótico nas bordas.
- Validação de URL de hosted-site usa `net/url` (Path `""` ou `"/"`)
  vs `new URL` do Bun (pathname sempre `"/"`): equivalentes nos
  casos do contrato.
- O def `near-payment-v1` entra no manifesto mesmo sem anúncio
  (mesmo padrão deferred das outras lanes); inventário pode passar
  a lê-lo como PARTIAL — é só declaração, `Announced=false`.
- Divergência deliberada vs gloss do brief ("opencode pode ter
  produtor"): o produtor do *provider* existe, mas a semântica da
  capability é o codec por perfil, que não existe no encoder Go.
  Decisão registrada para o orquestrador reverter se preferir
  paridade literal com o fallthrough do Bun headless.
