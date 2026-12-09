---
lane: agents2
status: done
model: Muse Ember 1.1 Free (opencode-go/muse-ember-1.1-free)
session: ses_da4938355ffd0QM86Gn2PRt7fi
updated: 2026-12-09T15:33:36Z
---

# Lane agents2 — agent_ext (13 capabilities)

Escopo: fechar `agent-background-work-v1`, `agent-create-operation-v1`,
`agent-error-link-v1`, `agent-plan-steps-v1`, `agent-waits-v1`,
`agent-welcome-v1`, `agent-import-v1` (servida não anunciada),
`agent-publish-v1` (idem), `agent-turn-retry-v1` (idem),
`agent-voices-v1`, `host-voice-model-v1`, `vault-member-save-v1`,
`sidebar-folder-pins-v1` (servida não anunciada).

Entrega: `go/internal/teamapi/agent_ext.go` (`WithAgentExt`) +
`go/internal/teamapi/agent_ext_test.go`. Write-only: sem build/vet/test/commit
(só `gofmt -w` nos dois arquivos).

## Arquivos criados

- `go/internal/teamapi/agent_ext.go` — rotas+produtores de waits/voices/
  host-voice-model, wrap de sidebar-folder-pins, upgrade de turn-retry,
  gating de publish/import, transformers puros de
  background/plan/error-link e seam de create-operation.
- `go/internal/teamapi/agent_ext_test.go` — testes herméticos (temp DB,
  fakes, zero rede/chaves/userData real).
- `docs/lanes/agents2.md` — este relatório.

## Implementado vs. adiado (com evidência)

### Anunciadas por esta lane (rota + produtor real + teste)

| Capability | Rotas | Produtor |
|---|---|---|
| `agent-waits-v1` | `POST /v1/agent-waits/list` , `/cancel` | tabela Bun `agent_waits` (DDL idêntico, migração 0034) via `SQLStore.AgentExtListWaits/DeleteWait/OpenWait`; anúncio quando o store resolve (`*SQLStore`) |
| `agent-voices-v1` | `POST /v1/agent-voices` , `/set` (Admin) | `liveVoice`/`spokenVoice` em `agent_json` via `SQLStore.AgentExtAgentVoices/SetAgentVoice` (precedente appearance) |
| `host-voice-model-v1` | `POST /v1/admin/host/voice-model` , `/change` (Admin) | `voice-preference.json` (store exportado `AgentExtVoicePreferenceStore`) + `runtimes/<dir>`; select persiste, remove apaga o diretório, cancel/download respondem snapshot honesto |
| `sidebar-folder-pins-v1` | mesmas 3 rotas de `sidebar-pins-v1` (extras) | `extras.PinsStore` já persistia `folderItems`; esta lane adiciona o gate por peer (strip em leitura e escrita para peer sem a capability, `route-sidebar-pins.ts:28-51`) e anuncia quando as rotas extras estão anexadas |

### Condicionais ao seam (anuncia só com produtor injetado)

- `agent-turn-retry-v1`: rotas já existiam (`turn_retry.go`, daemon com
  driver nil em `daemon/daemon.go:366` → 400 honesto). O driver Go não tem
  requeue de delivery falhada (a fila apaga o entry no `Finish`), então o
  produtor (turns lane) continua faltando. `WithAgentExt` troca os
  handlers in-place e anuncia **somente** com `deps.Retry != nil`.
  Hoje: não anunciada.
- `agent-publish-v1` / `agent-import-v1`: rotas já existiam nos extras
  (`extras/service.go:115-122`). Verificado no pin: falta **produtor**, não
  rota — o Bun headless fia `AgentTemplateService` sobre CentralAuth
  (`agent-template-service.ts:140`, `server-headless/main.ts:980-991`) e o
  `AgentImportService` com writer real (`main.ts:1015-1024`); no Go não há
  Publisher/Creator nem writer de agentes (`INSERT INTO projection_agents`
  não existe fora de testes). `WithAgentExt` injeta
  `deps.Publisher`/`deps.Creator` no `extras.Service` e anuncia só com
  ambos os seams presentes (publish ainda exige `AgentSource`, hoje só
  ID+Name em `daemon/admin.go:49-62`). Hoje: não anunciadas, handlers
  honest-400 como estavam.

### Não anunciadas com projeção/seam puro (condição de ativação)

- `agent-background-work-v1` / `agent-plan-steps-v1`: sem rota própria;
  projeções do evento `runtime-snapshot` (`runtime-snapshot.ts:188-239`,
  `turn-lifecycle.ts:585-596`). O Go não emite runtime-snapshot (lacuna
  registrada em `turns/subagents_producer.go:37-42`) e o ACP só expõe
  tool-call sink, sem registry de waiting-threads nem mensagens
  `${turnId}:plan`. Entregues os transformers puros
  `AgentExtWithRuntimeSnapshot{BackgroundWork,PlanSteps}[ForPeer]`.
  Ativação: lane do produtor de runtime-snapshot anexa os transformers no
  caminho de eventos e anuncia.
- `agent-error-link-v1`: projeção em eventos `error`; a fonte Bun é o link
  `accounts.google.com` do provider Codex (`turn-lifecycle.ts:294-297,2638`),
  inexistente no host só-opencode. Transformer puro
  `AgentExtWithErrorLink[ForPeer]` + `IsValidAgentExtErrorLink`. Ativação:
  produtor de erro ACP com `link`.
- `agent-create-operation-v1`: decoder `DecodeAgentExtCreateOperation`
  (UUIDv4, igual ao codec) + registry de idempotência em memória
  `AgentExtCreateOperationRegistry` (Begin/Wait/Complete/Fail, chave
  sha256(sender,operationId) como `agent-service.ts:630-634`). Sem rota de
  criação de agente no Go (só `GET /v1/agents`), anunciar agora seria
  fabricar produtor. Ativação: lane de criação (`POST /v1/agents`) consome o
  registry e anuncia.
- `agent-welcome-v1`: produtor e projeções já prontos
  (`turns/welcome_naming.go`, `teamapi/welcome_naming.go:571-594`); falta o
  chamador de criação. Esta lane só garante a def no manifesto.
  Ativação: criar agente chamar `DeliverWelcome` + `WithAgentWelcome(d.turns)`
  (função existente).
- `vault-member-save-v1`: produtor pronto
  (`SaveVaultTypedLoginForMember`, `vault_import_member_save.go:164`), mas
  o consumidor wire (`POST /v1/browser-secrets/respond-and-save`) é
  honest-empty em `browser_empty.go:1115-1139` (409 inativo, nunca salva).
  `WithAgentExt` chama o `WithVaultMemberSave` existente (garante a def,
  não anuncia). Ativação: lane browser-secret ligar o respond-and-save ao
  produtor e aplicar a linha documentada em
  `vault_import_member_save.go:45-54`.

## Coordinator wiring (linhas exatas)

Tudo em `go/internal/daemon/admin.go`, dentro de `AttachAdmin`, **depois**
da linha atual 79 (`d.logf("daemon: admin attached: %v", attached)`) —
ou seja, depois de `AddAdminRoutes` (linhas 63-78), para o wrap de
sidebar-pins encontrar as rotas extras:

```go
	// Agent extensions (lane agents2): waits/voices SQL stores,
	// host-voice-model preference store, sidebar-folder-pins gate.
	// Turn-retry/publish/import stay unannounced until their seams
	// (turns RetryTurn driver, marketplace Publisher/Creator) land.
	attachedAgentExt := d.router.WithAgentExt(d.sqlStore, teamapi.AgentExtDeps{
		Dir:   d.userData,
		Vault: d.vault,
		Extras: svc,
		OnWaitsChanged:         d.emitWaitsChanged,
		OnAgentVoicesChanged:   d.emitAgentVoicesChanged,
	})
	d.logf("daemon: agent ext attached: %v", attachedAgentExt)
```

- `d.sqlStore` é `*teamapi.SQLStore` e satisfaz `AgentExtWaitsStore` +
  `AgentExtVoicesStore` (asserts `var _` no arquivo da lane).
- `emitWaitsChanged`/`emitAgentVoicesChanged`: **não existem ainda** —
  o coordenador cria os dois helpers espelhando `emitMemoriesChanged`
  (daemon/events.go é do coordenador) e os referencia acima, ou omite os
  dois campos do deps (snapshots REST ficam completos sem o broadcast,
  como nos precedentes). Sem eles, nada quebra.
- `daemon/daemon.go:366` (`WithTurnRetry(d.sqlStore, nil)`): manter.
  Quando o turns lane implementar `RetryTurn`, passar o driver ali **ou**
  em `AgentExtDeps.Retry` (um dos dois; passar nos dois é inofensivo).
- Publish/import: quando houver Publisher/Creator reais (lane marketplace/
  account), passá-los em `AgentExtDeps.Publisher`/`Creator` na chamada
  acima (ou setar `svc.Publisher`/`svc.Creator` antes dela — o announce lê
  o service). Sem isso, seguem honest-400 não anunciadas.
- Welcome/create-operation: nenhum wiring agora. A lane de criação de
  agente anexa registry+decoder e chama o `WithAgentWelcome` existente.
- Background/plan/error-link: nenhum wiring agora (sem emissor de
  runtime-snapshot/error-link ainda).

Efeito esperado ao ligar o bloco: capabilities novas anunciadas =
`agent-waits-v1`, `agent-voices-v1`, `host-voice-model-v1`,
`sidebar-folder-pins-v1`. Os testes de presença/ausência em
`teamapi/admin_test.go:144-152` e `daemon/admin_test.go:35-44` não quebram
(checagem aditiva; publish/import continuam na lista de ausentes, correto).

## Testes escritos (não executados — regra write-only)

Todos herméticos (`t.TempDir()`, SQLite de teste via `sqlStoreFixture`,
fakes em memória, zero rede):

- `TestAgentExtAnnounceMatrixWithoutProducers` — matriz: sem seams, nada
  anuncia e `Validate()` passa; defs das 13 existem não anunciadas.
- `TestAgentExtVaultMemberSaveEnsuresDefUnannounced` — vault real em tmp:
  def garantida, não anunciada.
- `TestAgentExtWaitsRoundTrip` — open×2 (segundo com requestText > 2000),
  list (slice wire 2000, store mantém cheio), cancel + callback, segundo
  cancel 409 `agent_wait_gone`, agente desconhecido 404, body inválido
  400, claim gate 400/200.
- `TestAgentExtWaitsCap` — 20 opens ok, 21º = `ErrAgentExtWaitLimit`.
- `TestAgentExtVoicesRoundTripAndGates` — set/read, clear com null
  (liveVoice persiste em agent_json, spokenVoice some), validações 400
  (nome inválido, change vazio, duplicado, chave extra), desconhecido 404,
  gate Admin (member 403 / owner 200), callback.
- `TestAgentExtVoicesHiddenFilter` — hidden store real: snapshot filtra e
  set em hidden-agent 404.
- `TestAgentExtHostVoiceModel` — default, select persiste
  `voice-preference.json` (version 1), download/cancel honestos (fase
  error), remove apaga `runtimes/parakeet-ultra-int8`, inválidos 400,
  gate Admin 403, arquivo corrompido → defaults.
- `TestAgentExtSidebarFolderPinsGate` — extras real em tmp: peer com
  capability lê/escreve `folderItems`; peer sem capability não lê
  (strip) nem sobrescreve (write strip preserva o stored).
- `TestAgentExtTurnRetryUpgrade` — ordem de produção (nil → 400), upgrade
  com fake driver (204/plain+model, 409 unavailable, 400 modelo, 404).
- `TestAgentExtPublishImportAnnounceGating` — sem seams: não anunciadas +
  publish 400; com Publisher/Creator/AgentSource fake: anunciadas,
  `Validate()` ok, publish 200 via handler extras.
- `TestAgentExtBackgroundWorkProjection` /
  `TestAgentExtPlanStepsProjection` — picking de chaves, filtro sending,
  erro em não-array, pass-through de tipo errado, gate ForPeer, inputs
  não mutados.
- `TestAgentExtErrorLinkProjection` — link https copiado, http/drop em
  sending, erro em non-sending, validador, gate ForPeer, non-error events.
- `TestAgentExtCreateOperationDecode` / `...Registry` — decoder
  (válido/ausente/inválidos), owner/waiter/committed-replay, sender
  distinto, fail→retry, ctx cancelado, op vazia no-op, Complete duplo.

## Rascunho de entrada para `docs/go-migration-prompt.md` (Progresso)

> ### 2026-12-09 — Lane agents2: agent_ext (13 capabilities agents/voice/vault/sidebar) — write-only, sem verificação de build nesta lane
>
> - `agent-waits-v1` FECHADA e anunciada: rotas list/cancel sobre a tabela
>   Bun `agent_waits` (DDL idêntico), métodos `SQLStore.AgentExt*`
>   (list/delete/open com teto 20). Abertura de waits (tool `await_event`)
>   segue com a lane de turns; o store já expõe `AgentExtOpenWait`.
> - `agent-voices-v1` FECHADA e anunciada: read/set sobre
>   `liveVoice`/`spokenVoice` em `agent_json`; set é Admin (Bun "manage").
>   Nomes live = os 25 do codec; a preferência persiste mesmo sem relay
>   live-voice (owner-declined).
> - `host-voice-model-v1` FECHADA e anunciada com o subconjunto honesto:
>   store `voice-preference.json` (arquivo Bun), select/remove reais,
>   download/cancel respondem snapshot com fase `error`
>   (runtime-unavailable) — mesma resposta do Bun headless sem addon
>   sherpa; nenhum downloader fabricado. Select não afeta o
>   `voice.Service` em execução (config de startup) até o coordenador
>   ligá-lo ao store no daemon.
> - `sidebar-folder-pins-v1` FECHADA e anunciada: gate por peer sobre as
>   rotas extras existentes (strip de `folderItems` em leitura/escrita
>   para peer sem a capability).
> - `agent-turn-retry-v1`, `agent-publish-v1`, `agent-import-v1`:
>   verificadas servidas-não-anunciadas — falta produtor, não rota
>   (driver de retry sem requeue na fila; Publisher marketplace/CentralAuth
>   e Creator de agentes inexistentes no Go). `WithAgentExt` anuncia
>   automaticamente quando o coordenador injeta os seams.
> - `agent-background-work-v1`, `agent-plan-steps-v1`,
>   `agent-error-link-v1`, `agent-create-operation-v1`,
>   `agent-welcome-v1`, `vault-member-save-v1`: projeções/seams puros
>   entregues e **não anunciados**, com condição de ativação documentada
>   (produtor de runtime-snapshot; link de erro do Codex; rota de criação
>   de agente; consumidor respond-and-save). Welcome e vault-member-save
>   já tinham produtor — continuam não anunciadas até o chamador existir,
>   pela mesma regra das lanes anteriores.
> - Wiring: bloco único em `daemon/admin.go` AttachAdmin após
>   `AddAdminRoutes` (ver `docs/lanes/agents2.md` §Coordinator wiring);
>   anuncia +4 capabilities. Sem deps novos, sem edição de arquivos
>   compartilhados.

## Riscos / divergências honestas

1. **host-voice-model download = snapshot de erro.** Decisão deliberada
   (paridade com Bun headless sem addon), mas diverge de um juízo estrito
   de "produtor completo": se o orquestrador preferir, anunciar só com
   downloader real é uma linha — condicionar o announce a
   `deps.VoiceModels` customizado em vez de `Dir`. Registrado para revisão.
2. **Select não muda o serviço de transcrição em execução**: o
   `voice.Service` recebe `ModelID` por config no startup
   (`voice.ServiceConfig`); a preferência persistida só vale no próximo
   boot até o coordenador passar `AgentExtVoicePreferenceStore.Load()`
   ao `NewService`. O snapshot mente menos que isso: ele reporta a
   preferência, como o Bun (que lê a preferência a cada chamada).
3. **Voices set é Admin no Go** (aproximação do `requireAgentLevel
   "manage"` do Bun; não há access-level por agente neste host). Membro
   comum com chat num agente recebe 403 onde o Bun deixaria passar se a
   role do agente fosse manage dele.
4. **Waits**: list/cancel exigem agente conhecido via `Store.Agent`
   (404) e o hidden check é no handler (o prefixo `/v1/agent-waits/` não
   está em `bodyAgentIDChecked`, arquivo do coordenador). Semântica de
   chat-level do Bun não é replicada (mesma aproximação dos demais
   routes de membro).
5. **planSteps usa chaves `botId`** (codec v1) enquanto o snapshot interno
   do Bun usa `agentId` (`ipc-agent-runtime.ts:248`); o transformer segue
   o arquivo do codec de propósito — a lane do produtor de snapshot deve
   emitir as entradas já no shape do codec, como o adapter v8 faz.
6. **Registry de create-operation é só em memória**: replay após restart
   não é garantido (o Bun tem receipt durável na mailbox com janela de
   retry). Documentado no tipo; a lane de criação decide a persistência.
7. **Sidebar wrap depende da ordem de attach** (depois de
   `AddAdminRoutes`); se o coordenador chamar `WithAgentExt` antes, a
   capability não anuncia (seguro, mas silencioso — o log de retorno
   mostrará a ausência).
8. Não compilei nem rodei testes (regra da lane): erros de aridade/tipos
   residuais são do merge do coordenador. Conferi manualmente símbolos,
   colisões de nome no pacote (incl. helper `strPtr` já existente em
   `message_delete_test.go`, reutilizado) e assinaturas de
   `store.DB`, `agentAppearance*`, `retryTurn`, `extras.*`.

## Marcos

- 2026-12-09T15:33:36Z — início: docs/skills/codecs/Bun/Go lidos.
- 2026-12-09 — `agent_ext.go` criado (rotas waits/voices/voice-model,
  wrap sidebar-folder-pins, upgrade turn-retry, gating publish/import,
  transformers, registry create-operation).
- 2026-12-09 — `agent_ext_test.go` criado; `gofmt -w` aplicado nos dois.
