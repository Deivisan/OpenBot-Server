---
lane: uiblock_a
status: done
model: Muse Ember 1.1 Free (opencode-go/muse-ember-1.1-free)
session: ses_da41ce664ffeW3n3BAaLfaj0D5
host: pc
updated: 2026-12-09T17:52:00Z
---

# Lane uiblock_a — consumidores das facets vault/health/location

Prefixo único: `uiblock_a_` em `go/internal/turns/`
(`uiblock_a_facets.go`, `uiblock_a_facets_test.go`).
Não edita `uiblocks.go`, `uiblocks_ext.go`, `turns.go` nem outros
existentes. Host PC (deivihome, 16 cores; `test -d /sys/class/thermal`
é inconclusivo neste PC — hostname/CPU confirmam PC, e o brief diz PC).

## Marco: início/análise (2026-12-09)

Lidos: `AGENTS.md`; inventário §6 linhas 532-537 + §11 L5
(`ui-block-{vault,health,location}-v1` = MISSING/anunciada-no-Bun,
sem rotas próprias — são side-projections); contratos no fork pin
`5221b9a222`: `ui-block-vault-v1.ts`, `ui-block-health-v1.ts`,
`ui-block-location-v1.ts` (collect/apply depth-12 por
`(messageId,blockId)`; location codec `SharedLocation` com limites
lat ±90, lon ±180, accuracy ≤100000, capturedAt ≤64 parseável) e
`ui-blocks-v1.ts` (base strip vault/apiKey/location/health +
autoAnswer, budget 1M UTF-16).
Go existente: `turns/uiblocks.go` (`UiBlockProducer.ObserveToolCall`,
deriva request_location/read_health/write_health/request_vault_item
com facets `Location:true`, `Health`, `Vault{Kind}`; sink seam),
`turns/uiblocks_ext.go` (multiplexador ACP + sink persistente
idempotente), `teamapi/uiblocks.go` (contrato/normalize,
`ValidateUiBlockResponse`, `UiConfirmPreviewEdit`,
`ParseHealthRequest`), `teamapi/uiblocks_projection.go`
(`AddUiBlock{Vault,Health,Location}Requests`, `DecodeSharedLocationAnswer`),
`teamapi/uiblocks_ext.go` (`WithUiBlocksExt` projeta por claim mas
**não anuncia** as 3 facets: falta o consumidor da resposta — é
exatamente esta lane), `internal/vault` (`Vault.Save` → State;
brand/last4 calculados no save). Skills: golang-how-to,
golang-context, golang-testing, golang-safety.

Semântica Bun (fork, evidência):
- `AttentionRegistry.surfaceUiBlock` (attention-registry.ts:2553)
  persiste `question_prompt` + segura pending `responseKind:"ui-block"`;
  vault/health/location têm `detach` (late answer) via
  `#scheduleDetach`/`#detachPrompt`, timers `setTimeout` com
  `unref`, `clearTimeout` no resolve/expire; autoAnswer timer é da
  facet irmã (fora do escopo, mas o consumidor deve limpar timer de
  expiração próprio).
- `respondToPrompt` (:1087): `#saveVaultAnswer` (enteredVaultItem →
  `vaultItems.addEntered`, saved `{id,name,brand?,last4?}`,
  `vaultPromptResult` saved/skipped; estado congelado **sem**
  response quando vault não salvou — `frozenResponse=null`);
  `locationPromptResult` (prompts.ts:711: decodeSharedLocation →
  `status:"shared"` + coordenadas + `next`, senão texto livre →
  `place`, vazio → `declined`); `healthPromptResult` (:903:
  read → decodeHealthReadAnswer → shared+data/noData ou shared+text;
  write → decodeHealthWriteAnswer → saved/notSaved; vazio →
  declined; `healthAnswered` decide outcome);
  `uiBlockPromptResult` genérico com preview-edit (`uiConfirmPreviewEdit`,
  outcome `next` quando editado — facets aqui são form, edit não se
  aplica, mas o consumidor deve aplicar o split quando o contrato
  exigir, i.e. confirm com preview editável).
- Expiração: `#expirePrompt` → `uiBlockPromptResult{status:"expired"}`
  (success=false, next "block closed before user answered…"),
  estado `expired` persistido via `#resolvePersistedPrompt`;
  `#expireDetachedInChat` fecha detached antigos ao surgir card novo
  no mesmo chat (exceto saving/routine).
- Projeção por claim (team-api-server.ts:2127,3234;
  team-webrtc-host-peer.ts:1115,1538): só peers que claimaram
  `ui-block-{vault,health,location}-v1` recebem a facet re-anexada.

Desenho desta lane (só arquivos novos em turns):
- `UiBlockAFacetConsumer`: envolve o sink do `UiBlockProducer`
  existente (sem modificá-lo) — cada `UiBlockSurfaced` com facet
  vault/health/location vira um pending em store em memória
  (mutex, timers `time.AfterFunc` injetáveis via clock/`AfterFunc`
  seam para teste determinístico sem sleep real longo), chaveado
  por `(agentID,threadID,turnID,toolCallID,messageID,blockID)`.
- Resposta: `Respond(ctx, requestID/messageID, answers, responder?)`
  valida via `teamapi.ValidateUiBlockResponse` (shape), aplica
  preview-edit split quando aplicável, despacha por facet:
  vault → `enteredVaultItem` (porte) → saver injetável
  (adapter sobre `*vault.Vault`) → `saved` no bloco resolvido;
  location → `DecodeSharedLocationAnswer` (teamapi) → shared/place/
  declined; health → decode read/write answer (porte fiel de
  `health.ts` `parseHealthReadAnswer`/`decodeHealthWriteAnswer` +
  shaping de `healthReadData`) → shared/saved/notSaved/declined.
  Resultado volta como tool result JSON (o seam ACP/MCP injeta o
  `Responder` que entrega ao tool call bloqueado) e o estado
  resolvido (answered/closed/expired + outcome + vault.saved +
  preview editado) sai pelo `UiBlockAResolvedSink` injetável
  (o coordenador liga em `UpdateMessageUiBlock`).
- Expiração: TTL configurável por pending (default Bun-like:
  detach/expiry timers); `ExpireDue(now)` + `time.AfterFunc`;
  expirado responde expired e persiste estado expired.
- Claim: opção `Claims func() map[string]bool`/caps por peer —
  pending só registra facet que o peer claimou? Não: Bun projeta
  por claim mas produz sempre. Decisão: consumer registra sempre,
  mas a projeção de saída é responsabilidade do teamapi existente;
  o teste de claim desta lane verifica que o bloco **resolvido**
  (com `vault.saved`) projeta stripped no base e com facet só
  para peer que claimou (via `teamapi.WithConversationUiBlocks` +
  `AddUiBlockVaultRequests` etc.). Anúncio: **não** anunciar nesta
  lane (arquivos compartilhados são do coordenador); listar linhas.

Próximo: escrever `uiblock_a_facets.go` + testes.

## Marco: implementação criada (2026-12-09)

- `go/internal/turns/uiblock_a_facets.go`: `UiBlockAFacetConsumer`
  (store em memória com mutex, timers via seam `AfterFunc`
  injetável, relógio `Now` injetável). Registro a partir do sink
  do `UiBlockProducer` existente (`Sink()`; `Next` encadeia o sink
  persistente), classificação de facet por precedência Bun
  (vault > health > location). `ObserveToolCall`/`ACPSink`
  delegam ao seam `UiBlockAProducer` injetável.
- Resposta (`RespondAnswers`/`RespondResponse`): split
  `UiConfirmPreviewEdit` → checagem de chaves ⊆ perguntas fallback
  (Bun `promptAnswerMismatch`) → `uiBlockResponseFromAnswers`
  (porte de `structuredResponse`/`answersText`/`_text` fallback) →
  validação `teamapi.ValidateUiBlockResponse` → gate privilegiado
  → despacho: vault = `enteredVaultItem` (porte) +
  `UiBlockAVaultSaver` (adapter `NewVaultUiBlockASaver` sobre
  `*vault.Vault` real; `vaultPromptResult`, frozen sem response
  quando não salvou); location = `DecodeSharedLocationAnswer`
  (shared/place/declined); health = decode read/write (port de
  `health.ts`) + shaping `healthReadData` (shared/saved/notSaved/
  declined, outcomes "Health data shared"/"Saved to Apple Health",
  `healthAnswered`). Erro de save/validação mantém o pending.
- Lifecycle: timer de detach (default 10 min =
  `USER_ANSWER_LIMIT_MS`; vault sempre, health/location só com
  `DetachHealthLocation` — Bun só desanexa health/location quando
  o provider para de esperar, inobservável neste seam), resposta
  waiting no detach, late answer (`vaultLateAnswerText` /
  `lateAnswerText`) ao responder detached, `Expire` +
  `ExpireDetachedInChat` (estado expired, resultado expired com
  `success=false`). Bloco resolvido re-normalizado (read stored:
  segredos fora da response) e entregue ao `OnResolved`; entrega
  ao tool call via `UiBlockAResponder` injetável.
- `gofmt -w` + `GOMAXPROCS=4 go build ./internal/turns/` = OK
  (após corrigir escopo de `err` no dispatch). Vet/testes focados
  a seguir, com `uiblock_a_facets_test.go`.

## Marco: testes executados (PC, 2026-12-09)

- `gofmt -w` nos 2 arquivos (limpo).
- `GOMAXPROCS=4 go build ./internal/turns/` → OK.
- `GOMAXPROCS=4 go vet ./internal/turns/` → OK.
- `GOMAXPROCS=4 go test ./internal/turns -run 'TestUiBlockA' -count=1 -v`
  → **14 testes PASS** (location shared/place/declined/shape/claim;
  vault respond-and-save com vault real em TempDir + skipped +
  falha de save mantém pending + expiry inválida; health read
  shaping/data/noData + texto cru; health write
  saved/denied/notSaved/declined; decode rejects; detach+late
  answer; expire + expire-detached-in-chat; preview-edit aplicado;
  RespondResponse shape; seam fake producer + ACPSink; mapping
  enteredVaultItem/brand; bridge Driver + construtor com sink
  persistente encadeado + persistência do resolvido).
- `go test -race ./internal/turns -run 'TestUiBlockA' -count=1` → OK.
- `go test ./internal/turns -run 'TestUiBlock|TestProducer' -count=1`
  (regressão das lanes uiblocks/uiblocks2 no mesmo pacote) → OK.

## Coordinator wiring (linhas exatas — arquivos compartilhados NÃO editados)

Estado atual conferido no worktree: `turns.go:649` já registra
`d.uiBlockToolCallSink(rec)` e `daemon.go:498` já chama
`NewPersistentUiBlockProducer` com opts vazios. As linhas abaixo
substituem esse estado; ordem: (1) bridge de resposta, (2)
construtor do consumidor no daemon. O `turns.go:649` não muda.

### 1. `go/internal/turns/turns.go:1929` — bridge em RespondToPrompt

Antes:

```go
// RespondToPrompt resolves a held prompt the same way.
func (d *Driver) RespondToPrompt(id json.RawMessage, answers map[string][]string) error {
	for _, c := range d.liveClients() {
```

Depois:

```go
// RespondToPrompt resolves a held prompt the same way.
func (d *Driver) RespondToPrompt(id json.RawMessage, answers map[string][]string) error {
	if handled, err := d.respondUiBlockAFacetPrompt(id, answers); handled {
		return err
	}
	for _, c := range d.liveClients() {
```

(`respondUiBlockAFacetPrompt` está em `uiblock_a_facets.go`:
sem consumidor anexado ou sem pending com esse id, devolve
handled=false e o caminho ACP roda intacto; id JSON string/number
é decodificado para a chave do pending.)

### 2. `go/internal/daemon/daemon.go:498` — consumidor + produtor

Antes (linha atual):

```go
	d.turns.NewPersistentUiBlockProducer(d.sqlStore, turns.UiBlockProducerOptions{}, turns.UiBlockPersistOptions{Logf: d.logf})
```

Depois:

```go
	d.turns.NewUiBlockAFacetProducer(d.sqlStore, turns.UiBlockAFacetConsumerOptions{
		VaultSaver: turns.UiBlockAVaultSaverFunc(func(ctx context.Context, agentID string, item turns.UiBlockAVaultEntered) (teamapi.UiVaultSavedItem, error) {
			if d.vault == nil {
				return teamapi.UiVaultSavedItem{}, errors.New("vault unavailable")
			}
			return turns.NewVaultUiBlockASaver(d.vault).AddEntered(ctx, agentID, item)
		}),
		OnResolved: turns.UiBlockAPersistResolvedSink(d.sqlStore, d.logf),
		Logf:       d.logf,
		// Responder: func(requestID string, result turns.UiBlockAToolResult) {
		//     <completar a MCP tool call bloqueada — ver ativação>
		// },
	}, turns.UiBlockProducerOptions{
		VaultReady: func() bool { return d.vault != nil && d.vault.Status() == vault.StatusReady },
		// PlanCard: manter o seam que a lane uiblocks2 já previa
		// (nil = acknowledge_request recusado honestamente).
	}, turns.UiBlockPersistOptions{Logf: d.logf})
```

Notas: o saver é lazy porque `d.vault` só é criado em
`daemon.go:737`, depois da linha 498 — capturar o ponteiro na
construção pegaria nil para sempre. `context`, `errors`,
`teamapi`, `turns`, `vault` já estão importados em daemon.go.
`NewUiBlockAFacetProducer` (em `uiblock_a_facets.go`) encadeia o
sink persistente como `Next`, liga o `Sink` do produtor ao
consumidor, anexa o produtor (`AttachUiBlockProducer`) e registra
o consumidor para o bridge do item 1 — substitui a chamada atual
de `NewPersistentUiBlockProducer` sem mudar o comportamento de
derivação/persistência.

### 3. Anúncio das capabilities — NÃO virar ainda

`ui-block-vault-v1`/`ui-block-health-v1`/`ui-block-location-v1`
seguem **não anunciadas** (`teamapi/uiblocks_ext.go:304-310` só
anuncia `ui-blocks-v1`+`agent-task-ui-blocks-v1`, e o comentário
em `:41-60` diz exatamente que faltava este consumidor). Virar o
anúncio exige o `Responder` real (item 2): sem ele a resposta
resolve e persiste, mas nunca volta ao agente — anunciar faria o
app renderizar forms cujas tool results se perdem, a mesma
condição que uiblocks2 registrou. Quando o bridge MCP segurar as
tool calls, o flip é uma linha por capability na lista de
`WithUiBlocksExt` (`uiblocks_ext.go:281-287` + `:305-310`).

## Condição de ativação (fora desta lane, já registrada em uiblocks2)

O MCP bridge (`internal/mcp` + daemon) ainda não oferece
`request_location`/`read_health`/`write_health`/
`request_vault_item` ao agente nem bloqueia essas chamadas num
pending. Até lá o produtor só dispara para MCPs externos com
esses nomes, e o `Responder` do consumidor não tem para quem
entregar. Este lane entrega o consumidor completo e testado
(registro→resposta→save/decode→estado→persistência via sink);
falta só plugar `Responder` = completar a tool call MCP.

## Implementado vs. adiado

Implementado: registro de pending por facet a partir do sink do
produtor existente; respond-and-save do vault (entered item →
`vault.Vault` real via adapter, saved/brand/last4, skipped,
frozen sem response quando não salva); location
(shared/place/declined via codec `teamapi`); health (decode
read/write fiéis a `health.ts`, shaping `healthReadData`,
shared/saved/notSaved/declined, outcomes); timers de detach
(10 min, vault sempre; health/location por opção) + late answer;
expiração (`Expire`, `ExpireDetachedInChat`); preview-edit split
e aplicação; validação de shape (`ValidateUiBlockResponse`,
chaves ⊆ perguntas); seams injetáveis (producer/ACP, responder,
saver, relógio/timer, resolved sink); persistência do bloco
resolvido via `UiBlockAPersistResolvedSink`
(`UpdateMessageUiBlock`); bridge `Driver.RespondToPrompt`.

Adiado/bloqueado (honesto): entrega ao agente (`Responder` real
depende do bridge MCP — ver ativação); anúncio das 3
capabilities (item 3 acima); texto resolvido do question_prompt
(`questionPromptText` answered é da pending-answer lane; o sink
persiste com `text=nil`, preservando o texto); auto-answer e
preview-edit como capabilities próprias são de outras lanes
(o split/aplicação do edit existe aqui, mas a facet
`ui-block-preview-edit-v1` não é anunciada por esta lane);
visibilidade de agente oculto no `POST /v1/prompts/respond` para
pendings de facet (o check em `teamapi/pending_inputs.go:427`
consulta só holds ACP; sem ela, um prompt de agente oculto pode
ser respondido — o coordenador deve estender esse check ao
consumidor quando plugar o Responder).

Divergências registradas: (a) `AddedBy` do adapter recebe o
agentID (Bun passa o nome de exibição do agente); (b) nome do
card sem label usa `•••• ` + last4 de dígitos (Bun usa
`number.slice(-4)` cru — difere só para número formatado);
(c) detach de health/location é opt-in aqui (Bun desanexa só
quando o provider para de esperar, inobservável neste seam);
(d) pendings não sobrevivem a restart (Bun expira prompts no
`clearPrompts` com exceções de recuperação; aqui o estado já
resolvido sobrevive via `UpdateMessageUiBlock`, o pending vivo
não).

## Rascunho para `docs/go-migration-prompt.md` (Progresso)

### 2026-12-09 — UI-block facets answer consumers (uiblock_a): vault/health/location

- `go/internal/turns/uiblock_a_facets.go` (+ teste hermético,
  executado no PC: build/vet/test focados verdes, race limpo):
  consumidor de resposta/estado das facets
  `ui-block-vault-v1`, `ui-block-health-v1` e
  `ui-block-location-v1` sobre o `UiBlockProducer` existente —
  registro de pending a partir do sink, timers de detach/late
  answer, expiração, preview-edit, respond-and-save do vault
  (`enteredVaultItem` → saver injetável/`vault.Vault` real),
  decode location (`SharedLocation`) e health read/write
  (port de `health.ts` + shaping), estado resolvido
  re-normalizado (segredos fora) entregue a sink injetável
  (`UpdateMessageUiBlock`) e resultado da tool call a responder
  injetável (seam ACP/MCP).
- Testes: produtor real (fake tool calls) para as 3 facets,
  vault real em TempDir, fake producer + ACPSink, timer manual
  (detach/expiry sem sleep), projeção por claim via teamapi
  (base strip vs facet claimada), shape inválido mantém pending.
- **Não anunciado**: as 3 capabilities seguem não-anunciadas —
  falta o bridge MCP segurar as tool calls para o `Responder`
  entregar o resultado ao agente (condição de ativação em
  `docs/lanes/uiblock_a.md`, com as linhas exatas do coordenador:
  `turns.go:1929` bridge, `daemon.go:498` construtor).
