---
lane: provider_markers
status: done
model: muse-ember-1.1-free
session: ses_da3e8ebcaffdeCgY6y6YJHcAL2
host: pc
updated: 2026-12-09T15:39:40-03:00
---

# provider_markers

Objetivo: fechar `opencode`, `local-providers`, `local-providers-v2`,
`local-providers-v3`, `open-providers-v1`, `provider-many-accounts-v2` com
encoder/seleção provider-aware (host só oferece opencode). Arquivos novos
`go/internal/teamapi/provider_markers_*` apenas. Sem editar
`providers_gated.go`, `providers_tail*.go`, `baseline_caps_ext.go`, `daemon*.go`.

## Marco 0 — início (2026-12-09T15:35-03:00)

- Host detectado: PC `deivihome` (Ryzen 7 5700G, 16 cores, x86_64); o teste
  `/sys/class/thermal` existe em qualquer Linux, mas o brief manda PC e o
  ambiente confirma. Ciclo PC focado (gofmt/build/vet/test da package).
- Skills: `golang-how-to` + `golang-testing` + `golang-safety` carregadas.
- Pendente: ler inventário §providers, contratos no fork @5221b9a, Go
  `providers_*.go`, `rout_ext.go`, `remote/events.go`.

## Marco 1 — auditoria (2026-12-09T15:37-03:00)

Fork @5221b9a (evidência):

- Markers são perfil de codec, não rotas: `opencode` (v4), `local-providers`
  (v5.ts:12), `local-providers-v2` (v6.ts:13, TEAM_CURSOR_CLINE_CAPABILITY),
  `local-providers-v3` (v7.ts:13, TEAM_PI_MUSE_CAPABILITY), `open-providers-v1`
  (v8.ts:12). Sem caso no switch `#servedCapabilities`
  (team-api-server.ts:3595) → fallthrough `return true` no Bun headless,
  sujeito só ao filtro de visibilidade por protocolo (registry
  current.ts:669-674: since 1 bootstrap, v3 since7, open since8;
  many-accounts v1/v2 since10, linhas 939/979).
- Seleção por peer: `eventProtocol(caps)` (team-api-server.ts:4141-4144):
  open→8, v3→7, v2→6, local→5, opencode→4, senão 1. Encoder por protocolo
  (team-api-server.ts:2090-2098) + visibilidade:
  `src/main/team-api/provider-visibility.ts` — FROZEN_PROVIDERS 1:[codex,
  claude,grok] 4:+opencode 5:+antigravity,acp 6:+cursor,cline 7:+pi,muse,
  8:open (sem match no mapa → nada oculto); `hiddenProviderAgentIds` +
  `project()` (auth.kind→unknown, status cliVersion/message→null,
  snapshot/page/approval/request null propaga, agentOrder/agentIds/agents/
  agentAssignments/typingAgentId/leadAgentId filtrados).
- v8 base: providers/authKinds `"open"` (v8-base.ts:36-37) =
  PROVIDER_ID_PATTERN `/^[a-z][a-z0-9-]{0,63}$/` (agent-providers.ts:33;
  provider-aware-codec.ts isProfileProvider). AGENT_PROVIDERS tem 18 ids.
- `provider-many-accounts-v2`: codec puro de limite por peer (100/v1:20/
  frozen:10, provider-many-accounts-v2.ts); seleção já portada em
  `providers_tail_caps.go` (`ProvidersTailPeerAccountLimit`), que recusou
  anunciar sob o lock — mas `provider-many-accounts-v1` já é anunciado no
  Go (providers_gated.go:352) com a base accounts/list gated-400 nos dois
  hosts. Mesma razão de fallthrough vale para v2 (Bun anuncia, §8).

Go existente:

- Constantes já declaradas em `baseline_caps_ext.go:217-221`
  (OpenCode/LocalProviders/LocalProvidersV2/V3/OpenProvidersV1) com defs
  ensured e NÃO anunciados (deferral: sem seleção provider-aware);
  `ProviderManyAccountsV2Capability` em `providers_tail_caps.go:66`.
  Não redeclarar; reutilizar.
- `RoutinesMarkersEventProtocol` (routines_markers.go:716) já espelha
  eventProtocol — reutilizar, não duplicar. A condição de ativação (e)
  daquela lane: seleção provider-aware → anunciar os cinco.
- `remote/peer.go`: peerProtocol fixo 10, encoder não ramifica por marker;
  `remote/events.go` projeta por peer via EmitMapForPeers (ponto de fiação
  do coordenador). Validate aceita anunciado sem rotas (precedente:
  literais de anexo em baseline_caps_ext.go).

Desenho desta lane (arquivos novos `provider_markers_*.go`):

1. Perfis v1–v8 (FROZEN + open/pattern), `isAgentProvider` (18),
   `ProviderMarkersPeerProtocol` = wrapper do mirror existente.
2. Projeção pura portada de provider-visibility.ts sobre JSON decodificado
   (`any`): hidden IDs por roster {id,provider} + project completo.
3. Conjunto real do host via seam `ProviderMarkersDeps.HostProviders`
   (nil = default `[opencode]` do lock; slice explícito usado como está).
   Verdade do marker P: existe provider do host ∈ vocabulário(P)
   (v8: pattern) — matriz testável; com {opencode} os cinco são verdadeiros
   (paridade Bun headless provada por fallthrough). many-accounts-v2:
   verdade = seleção de limite presente (paridade v1 já anunciado).
4. Attach `WithProviderMarkers` idempotente, sem rotas, anuncia só os
   verdadeiros; auditoria defensiva `ProviderMarkersAudit`.

## Marco 2 — implementação (2026-12-09T15:39-03:00)

- Criado `go/internal/teamapi/provider_markers.go`: vocabulários FROZEN
  v1–v7 + open v8 (pattern), `IsAgentProvider` (18), seleção via
  `RoutinesMarkersEventProtocol` (sem duplicar), projeção portada de
  provider-visibility.ts (hidden IDs + project recursivo completo:
  auth→unknown, status cliVersion/message→null, snapshot/page/
  approval/request propagam null, agentOrder/agentIds/agents/
  agentAssignments/typingAgentId/leadAgentId), verdade por conjunto
  real (`ProviderMarkersAudit`), attach idempotente sem rotas.
  Constantes reutilizadas de baseline_caps_ext.go/providers_tail_caps.go.

## Marco 3 — testes (2026-12-09T15:39-03:00)

- Criado `provider_markers_test.go` (matriz peer×protocol×provider,
  projeção completa, raízes/escalares, auditoria, attach/idempotência
  com baseline+tail). Hermético: fakeStore, zero rede/disco.
- Execução no PC (workdir `go/`):
  - `GOMAXPROCS=4 go build ./internal/teamapi` → BUILD-OK
  - `GOMAXPROCS=4 go vet ./internal/teamapi` → VET-OK
  - `GOMAXPROCS=4 go test ./internal/teamapi/ -run 'TestProviderMarkers' -count=1 -v`
    → PASS (ok 0.007s; 11 testes + subtestes)
  - Vizinhos: `-run 'TestProvidersTail|TestProvidersPartial|TestBaselineCapsExt|TestRoutinesMarkers'`
    → ok 0.025s
  - `gofmt -l` limpo nos dois arquivos. Não rodei `go test ./...`
    (regra da lane) nem a package inteira com outras lanes escrevendo.
  - Re-run focado após lanes vizinhas escreverem na árvore: ok 0.007s.
- Status final: done (camada pura + attach prontos; fiação é do
  coordenador — linhas abaixo).

## Implementado vs. bloqueado

Implementado: vocabulários FROZEN v1–v7 + open v8/pattern; seleção
peer→codec (reusa mirror existente); projeção provider-visibility
completa sobre JSON decodificado; verdade dos 6 markers derivada do
conjunto real do host; attach anunciando os verdadeiros.

Bloqueado/fora de escopo (sem produtor fabricado): seleção aplicada
no fan-out de eventos e nas respostas HTTP de agentes depende do
coordenador (remote/events.go, tasks.go) — sem isso o anúncio não
deve ir ao ar (condição documentada no header do arquivo). O codec
HTTP provider-aware completo do provider-aware-codec.ts (3007 linhas:
validação de requests/respostas/eventos por perfil) não foi portado;
entregue a metade de visibilidade/seleção que governa os markers +
projeção de valores já decodificados, que é o que os markers anunciam.
accounts/list segue gated-400 nos dois hosts (paridade v1).

Anunciadas (no attach, com o conjunto default {opencode}): as seis —
opencode, local-providers, local-providers-v2, local-providers-v3,
open-providers-v1, provider-many-accounts-v2. Justificativa: fallthrough
do Bun headless (sem caso no switch) + seleção/projeção reais nesta
lane; conjunto vazio do host anuncia nenhuma.

## Linhas do coordenador (exatas)

1. `go/internal/daemon/daemon.go`, após a linha 782
   (`d.router.WithProvidersTailCapabilities()`), inserir:

```go
if announced := d.router.WithProviderMarkers(teamapi.ProviderMarkersDeps{}); len(announced) > 0 {
	d.logf("daemon: provider markers announced: %v", announced)
}
```

   (`ProviderMarkersDeps{}` = default do lock {opencode}; explícito
   seria `HostProviders: []string{"opencode"}` — equivalente.)

2. `go/internal/remote/events.go:27` — hoje:
   `g.EmitMapForPeers(ev.Map(), FeedbackWireProjectTurnEventForPeer)`
   Compor a projeção provider-aware (roster via hook novo no Glue,
   padrão SetPeerCapabilitiesHook em remote/peer.go:24, suprido pelo
   daemon a partir do store):

```go
g.EmitMapForPeers(ev.Map(), func(payload map[string]any, peer teamapi.PeerContext) map[string]any {
	projected := FeedbackWireProjectTurnEventForPeer(payload, peer)
	if projected == nil {
		return nil
	}
	return teamapi.ProviderMarkersProjectMapForPeer(projected, peer, g.agentRoster())
})
```

   Sem roster ainda, `nil` no lugar de `g.agentRoster()` já oculta
   objetos com provider fora do perfil (self-hide); refs por id
   exigem o roster. Aplicar o mesmo no `EmitMap` genérico quando ele
   carregar eventos de agente.

3. Follow-up (respostas HTTP): aplicar
   `ProviderMarkersProjectForPeer(value, req.Peer.Capabilities, roster)`
   na saída de `listAgents` (`go/internal/teamapi/tasks.go:157`) —
   espelha o peerView do Bun (team-api-server.ts:2260). Não fiz porque
   tasks.go é arquivo compartilhado de outra lane.

## Rascunho para docs/go-migration-prompt.md (Progresso)

- provider_markers: seleção provider-aware (v4–v8) + projeção de
  visibilidade portadas de provider-visibility.ts; markers
  opencode/local-providers{,-v2,-v3}/open-providers-v1 e
  provider-many-accounts-v2 anunciam sob {opencode} (paridade
  fallthrough Bun headless), gated no attach por conjunto real do
  host. Falta só o coordenador: 1 linha no daemon + compor a projeção
  no fan-out de eventos (remote/events.go:27). Testes focados verdes.

## Riscos/divergências

- Anunciar sem a linha 2 do coordenador deixa o peer selecionar codec
  que o fan-out ainda não honra para refs por id (self-hide por campo
  provider funciona mesmo sem roster). Por isso o attach deve subir
  no mesmo batch da fiação.
- `provider-many-accounts-v2` anunciada diverge da recusa anterior da
  lane providers_tail; fundamento: v1 já anunciado no Go com a mesma
  base gated e o Bun anuncia v2 por fallthrough (§8). Reverter = não
  chamar o attach para esse marker (1 linha).
- A projeção opera sobre valores JSON-decoded; payloads Go com
  `[]string`/structs precisam do round-trip que EmitMapForPeers já faz.
