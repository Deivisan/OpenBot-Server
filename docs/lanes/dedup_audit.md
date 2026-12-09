---
lane: dedup_audit
status: done
model: muse-ember-1.1-free
session: ses_da3d2c42bffex8yJCUXdbLLJZB
host: pc
updated: 2026-12-09T16:02:36-03:00
---

# dedup_audit — anúncios/attachs duplicados (wave7): dono único, patches exatos

Read-only: nenhum código editado (só este relatório). Linhas conferidas em
2026-12-09T16:02:36-03:00 (árvore móvel — lanes irmãs editando; HEAD `a794947`,
250 caps). Itens da `audit_wave7.md:99-101`: `chat-history-v1`,
`media-approval-choice-v1`, `agent-welcome-v1`/`queue-welcome-v1`,
`installed-skills`, `agent-usage-limit-v1`.

## Veredito em 1 frase

Hoje **nenhum dos 5 duplica no wire nem tem rota morta no daemon**: o duplicado
é de *log/retorno de attach* (vários `With*` devolvem o mesmo nome) e de
*anunciadores latentes* (gates divergentes que só mordem se outro caller passar
a seam). Fonte única = manter 1 announcer por item e deletar os flips dos
demais (patches abaixo); o `ensure` de def de cada attach fica (é idempotente).

## Mecanismo (por que não vaza pro wire — e onde vazaria)

- `teamapi.go:387-408` `Capabilities()`: emite `def.Name` **uma vez por
  CapabilityDef** anunciada e servida. **Sem dedup** por nome.
- `admin.go:157-163` `setAnnouncedLocked`: flipa **todas** as defs homônimas.
  Logo, 2 defs homônimas anunciadas ⇒ nome 2× no wire.
- `agent_settings_routes.go:43-62` `ensureCapabilityDefLocked`: procura a 1ª def
  homônima, faz merge de refs sem duplicar, senão appenda 1 def. **Todos** os
  attaches dos 5 itens usam esse helper (ou o guardado
  `ensureWelcomeNamingDef`, `welcome_naming.go:480-487`) ⇒ **1 def por nome**
  ⇒ wire sai único. Conferido: nenhum dos 5 nomes está em
  `capabilityDefs()` (`teamapi.go:441+`) nem em `CapabilityDef{Name: "<nome>"}`
  literal no package (grep vazio).
- `teamapi.go:237-263` `lookupLocked` (first-match): 1º scan exato
  (method+pattern literal), 2º paramétrico; o 1º match vence — 2ª registration
  do mesmo method+path é **morta** (nunca roda). `Validate()`
  (`teamapi.go:366-381`) **não** checa nome duplicado nem rota duplicada.
- Evidência empírica (dump real wave7, 243 caps,
  `/tmp/opencode/audit_wave7_caps.txt`): cada um dos 5 nomes aparece **1×**
  (`grep -cx`); `sort|uniq -d` vazio em todo o dump.

## Tabela: duplicado → dono atual (efetivo no daemon) → fix

| Item | Donos latentes (quem flipa) | Dono efetivo hoje | Rota morta hoje? | Fix (resumo) |
|---|---|---|---|---|
| `chat-history-v1` | `WithConvExt` (`conv_ext.go:260`) + `WithChatHistoryCapabilities` (`chat_history_caps.go:763`) | os dois, em sequência: daemon `daemon.go:552` → `:562`; o 2º re-decide e pode vetar (`:764-775`) | **Não** — rotas só no `WithConvExt` (`:219-236`, guard `:231-235`); o attach final não appenda as 4 rotas, só upserta direct-messages (`:736-740`) | Dono = `WithChatHistoryCapabilities` (gate estrito); remover flip do conv_ext |
| `media-approval-choice-v1` | `WithRoutExt` (`rout_ext.go:243`), `WithFeedbackFinalCapabilities` (`feedback_final_caps.go:196`), `WithMediaTailCapabilities` (`media_tail_caps.go:471`), `WithWebhookMiscCapabilities` (`webhooks_misc_caps.go:194`), `WithChannelTailCapabilities` (`channel_tail_caps.go:200`) | só `WithFeedbackFinalCapabilities`: daemon `daemon.go:883` passa registry real (`:882`); rout_ext (`:472`) e media_tail (`:634`) sem registry; webhook_misc (`:1070`) sem `MediaApproval` | **Não** — rotas só no `WithRoutExt` (`rout_ext.go:218`); feedback/media_tail fazem swap/upsert in-place (`feedback_final_caps.go:191-195`, `media_tail_caps.go:453-470`). Latente: webhook_misc/channel_tail anunciariam **sem swap** (handler rout_ext com registry nil ⇒ 400 honesto atrás de cap anunciada) | Dono = feedback_final; remover flips dos outros 4 + tirar o nome dos retornos/log de webhook_misc e channel_tail |
| `agent-welcome-v1` + `queue-welcome-v1` | `WithAgentCreateCapabilities` (`agent_create.go:652-660`), `WithQueueLifecycleFinal` (`queue_lifecycle_final.go:119-120`), `WithAgentWelcome` via `queue_ext.go:143`, `agent_tail_caps.go:725`, `agent_events.go:267` | `WithAgentCreateCapabilities` (daemon `admin.go:295`, Welcome=`d.turns`, gate Store+Welcome; é o produtor: `POST /v1/agents`→`DeliverWelcome`, `agent_create.go:606-607`); queue_final (`admin.go:307`) só re-asserte (header `queue_lifecycle_final.go:86`); os 3 delegados estão inertes (daemon não passa `WelcomeDriver`: `admin.go:78`, `:280`) | **Não** — caps sem rotas (marker-only); defs via ensure guardado | Dono = agent_create; remover flips de queue_final e as 3 delegações `WithAgentWelcome` |
| `installed-skills` | `WithSkillsTailCapabilities` (`skills_tail_caps.go:152,155`) + `WithFeedbackMemoriesCapabilities` (`feedback_memories_caps.go:145`) | skills_tail primeiro (daemon `admin.go:370` antes de `:373`); o feedback só confirma | **Não** — rota única `GET /v1/agents/{id}/skills` guardada por `hasRouteLocked` nos dois (`skills_tail_caps.go:141-151`, `feedback_memories_caps.go:137-144`); handler é a mesma função com a mesma factory derivada de `adminDeps`. `WithBaselineCapsExt` (`baseline_caps_ext.go:387-388`) só ensure- def (defers), nunca anuncia | Dono = skills_tail; remover register+announce do feedback_memories |
| `agent-usage-limit-v1` | `WithAgentUsageLimit` (`agent_settings_routes.go:282`, append sem guarda `:280`), `WithAgentTailCapabilities` (`agent_tail_caps.go:862-868`, upsert), `WithAnnounceAuditCapabilities` (`announce_audit_caps.go:346-352`, upsert), `WithAgentAdminFinalCapabilities` (`agent_admin_final_producers.go:1542-1543`, upsert) | admin_final: daemon `admin.go:344` constrói switcher do store e upserta **por cima** das rotas placeholder do settings attach (`admin.go:178`, Store-only ⇒ retorna nil = o `[]` da wave7); tail (`:280`) e audit (`:317`) sem switcher no daemon | **Não hoje** — upsert in-place (`agent_admin_final_producers.go:1494-1504,1540-1541`) substitui o handler do slot. Latente: o append sem guarda do settings é o único não-upsert — chamado 2× ou depois do admin_final, vira rota morta silenciosa (first-match) | Dono = admin_final; settings vira placeholder upsert-only sem anúncio; remover blocos de tail e announce_audit |

## Patches exatos do coordenador (antes → depois)

### 1. chat-history-v1 — dono: `WithChatHistoryCapabilities`

`go/internal/teamapi/conv_ext.go:260-262` — remover o flip (rotas e ensure ficam):
```go
// antes
	if deps.Channels != nil && deps.ContextOps != nil {
		r.setAnnouncedLocked(ConvExtChatHistoryCapability)
	}
// depois
	// chat-history-v1 NÃO é anunciada aqui: quem anuncia é
	// WithChatHistoryCapabilities (chat_history_caps.go), cujo gate
	// (chatHistoryContextOpsReady) rejeita adapter typed-nil/port-less
	// que o != nil acima aceitaria. Este attach só registra as rotas
	// e a def.
```
Manter o veto em `chat_history_caps.go:764-775` (force `Announced=false` quando
o gate falha) — não é announcer concorrente, é guarda. Atualizar comentários:
`conv_ext.go:57` ("announced only when...") e
`go/internal/turns/context_final_wiring.go:37-40` ("WithConvExt announces ...
(+ chat-history-v1 with channels)" → "WithConvExt registra as rotas; quem
anuncia chat-history-v1 é WithChatHistoryCapabilities, com a mesma instância
de ops").
Testes a ajustar (esperam anúncio só via WithConvExt):
`conv_ext_test.go:558` (e o bloco `:547`), `context_session_port_test.go:225`,
`turns/context_final_wiring_test.go:408-433` — passar a anexar
`WithChatHistoryCapabilities` antes de assertar anúncio.
Risco residual documentado: o guard de early-return do conv_ext
(`conv_ext.go:231-235`) chaveia em *def existente* — se outro attach
ensure-ar a def antes (ex.: chat_history antes do conv_ext), o conv_ext
retorna sem appendar rotas ⇒ 404 + cap vetada. Ordem atual do daemon
(`daemon.go:552`→`:562`) está correta; troca sugerida (mesma patch):
condição `if def.Name == ConvExtChatHistoryCapability` → também exigir
`r.hasRouteLocked("POST", ConvExtAgentHistoryDeleteRoute)`.

### 2. media-approval-choice-v1 — dono: `WithFeedbackFinalCapabilities`

a) `go/internal/teamapi/rout_ext.go:243` — remover a linha:
```go
// antes
	announce(RoutExtMediaApprovalChoiceCapability, deps.MediaApproval != nil)
// depois
	// media-approval-choice-v1: rotas registradas aqui; o anúncio é do
	// WithFeedbackFinalCapabilities (swap com o registry real). Sem
	// registry nos deps, os handlers respondem o 400 honesto do rout_ext.
```
b) `go/internal/teamapi/media_tail_caps.go:445-473` — remover o bloco inteiro
`if mediaTailPresent(deps.MediaApproval) && deps.Store != nil { ... }`
(upsert+`setAnnouncedLocked`+append). Manter o ensure em `:425-429`.
c) `go/internal/teamapi/webhooks_misc_caps.go:194` — remover a linha
`announce(RoutExtMediaApprovalChoiceCapability, deps.MediaApproval != nil && mediaServed)`
e o cálculo `:186-193`; e em `webhookMiscAnnouncedLocked` (`:200-212`) tirar o
nome do retorno (é o que polui o log do daemon em `daemon.go:1070-1074`):
```go
// depois (dentro do loop de :201-204)
	for _, name := range webhookMiscOrder {
		if name == RoutExtMediaApprovalChoiceCapability {
			continue // anunciado pelo feedback_final; fora do retorno/log daqui
		}
		known[name] = true
	}
```
O ensure da def continua pelo loop `:167-169`.
d) `go/internal/teamapi/channel_tail_caps.go:186-200` — remover o comentário +
`mediaServed` + `announce(RoutExtMediaApprovalChoiceCapability, mediaServed)`;
e `:213` `RoutExtMediaApprovalChoiceCapability: true` → `false` (modelo das
linhas delta/client-id `:214-215`) para sair do retorno/log.
Testes a ajustar: `rout_ext_test.go:621`, `media_tail_test.go:298,360`,
`channel_tail_test.go:455,494`, `webhooks_misc_test.go:260-276`
(`TestWebhookMiscMediaAnnouncementGatedOnRegistry` → passa a esperar
"não anuncia aqui; feedback_final anuncia"). `feedback_final_test.go:442-499`
fica como a suíte do dono.

### 3. agent-welcome-v1 / queue-welcome-v1 — dono: `WithAgentCreateCapabilities`

a) `go/internal/teamapi/queue_lifecycle_final.go:119-120` — remover:
```go
	flip(queue.LifecycleAgentWelcomeCapability, AgentWelcomeCapability)
	flip(queue.LifecycleQueueWelcomeCapability, QueueWelcomeCapability)
```
(manter os ensures `:101-102`; corrigir o header `:85-89`: apagar
"welcome announcements are owned there; this call re-asserts them
idempotently" → "welcome announcements are owned by WithAgentCreateCapabilities;
this attach only ensures the defs").
b) `go/internal/teamapi/queue_ext.go:142-144` — remover o bloco
`if deps.WelcomeDriver != nil { announced = append(..., r.WithAgentWelcome(...)) }`.
c) `go/internal/teamapi/agent_tail_caps.go:723-726` e `:916` — remover
`var welcomeAnnounced`, a delegação e o `append` final (ensure `:914` fica).
d) `go/internal/teamapi/agent_events.go:266-268` e `:328` — idem
(ensure `:326` fica).
e) `go/internal/teamapi/welcome_naming.go:571-594` — com os callers removidos,
`WithAgentWelcome` fica sem uso no daemon: remover a função e migrar
`welcome_naming_test.go:270,289` para `WithAgentCreateCapabilities`.
(Coordenador pode optar por manter a função exportada como helper; se manter,
a doc `:574-582` passa a dizer "histórico; não chamar — quem anuncia é o
agent_create".) Testes das delegações a ajustar:
`agent_tail_test.go:536-544`, `agent_events_test.go:205-218`.

### 4. installed-skills — dono: `WithSkillsTailCapabilities`

`go/internal/teamapi/feedback_memories_caps.go:136-147` — remover o bloco
register+announce (manter o ensure `:130-131`):
```go
// depois do ensure, o bloco if deps.SkillsMarketplace != nil { ... } inteiro sai,
// substituído por:
// installed-skills é registrado/anunciado só pelo WithSkillsTailCapabilities
// (skills_tail_caps.go), que roda antes no daemon e certifica a rota pelo
// hasRouteLocked; aqui fica apenas a def garantida.
```
Corrigir o header `:99-100` ("the installed-skills route (announced with a
marketplace factory)" → "route registered/announced by skills_tail").
Testes a ajustar: `feedback_memories_test.go:201` (tirar `installed-skills` da
lista "full deps announce"), `feedback_memories_test.go:376` se assertar
anúncio; `skills_tail_test.go:158-166`
(`TestSkillsTailPreExistingRouteAnnounces` — o cenário "feedback registrou
antes" deixa de existir; reescrever passando a factory ao skills_tail) e
`skills_wire_test.go:194-232` (ordem feedback-first). O caso
`hasRoute` de `skills_tail_caps.go:154-156` pode ficar (certifica rota
legada de terceiros) ou sair junto — se sair, deletar junto.

### 5. agent-usage-limit-v1 — dono: `WithAgentAdminFinalCapabilities`

a) `go/internal/teamapi/agent_settings_routes.go:278-286` — trocar append cego
por upsert e remover o anúncio:
```go
// antes
	r.routes = append(r.routes, routes...)
	r.ensureCapabilityDefLocked(AgentUsageLimitCapability, routeRefsOf(routes))
	if deps.Switcher != nil {
		r.setAnnouncedLocked(AgentUsageLimitCapability)
		return []string{AgentUsageLimitCapability}
	}
	return nil
// depois
	for _, route := range routes {
		replaced := false
		for i := range r.routes {
			if r.routes[i].Method == route.Method && r.routes[i].Pattern == route.Pattern {
				r.routes[i].Handler = route.Handler
				r.routes[i].Capability = route.Capability
				replaced = true
				break
			}
		}
		if !replaced {
			r.routes = append(r.routes, route)
		}
	}
	r.ensureCapabilityDefLocked(AgentUsageLimitCapability, routeRefsOf(routes))
	// Sem anúncio aqui: quem anuncia é o WithAgentAdminFinalCapabilities
	// (switcher construído do store), que upserta estas rotas com o
	// produtor real. Este attach deixa o placeholder honesto
	// (lista vazia / switch 400) enquanto o final não roda.
	return nil
```
(corrigir a doc `:267-271` na mesma troca.)
b) `go/internal/teamapi/agent_tail_caps.go:862-869` — remover o bloco
upsert+announce (manter ensure `:858-861`).
c) `go/internal/teamapi/announce_audit_caps.go:346-353` — remover o bloco
usage-limit (manter ensures via `:309-311` e refs `:169-171`; corrigir a
nota `:29-31`).
Testes a ajustar: `agent_settings_limits_test.go:194-235`
(anúncio via settings/switcher → migrar p/ admin_final),
`agent_tail_test.go:476,486`. Os deps `Switcher`/`UsageSwitcher` dos dois
attaches ficam inertes — coordenador decide deprecar os campos numa patch
seguinte (não nesta, para não quebrar assinaturas de lanes irmãs).

### Hardening opcional do mecanismo (fora dos 5, recomendado)

`go/internal/teamapi/teamapi.go:387-408` — dedup barato em `Capabilities()`:
```go
	seen := make(map[string]bool, len(r.defs))
	...
		if served && !seen[def.Name] {
			seen[def.Name] = true
			announced = append(announced, def.Name)
		}
```
e em `Validate()` (`:366-381`) falhar em nome de def duplicado (seen-map no
loop das defs). Sem isso, qualquer attach futuro com def append cego
(existem padrões assim em `channels.go:102`, `browser_empty.go:315`) volta a
vazar nome duplicado pro wire — hoje nenhum dos 5 itens faz isso.

## Testes executados (PC, focado — sem gate completo)

```sh
cd go
GOMAXPROCS=4 go test ./internal/teamapi/ -count=1 -run 'TestChatHistory|TestConvExt|TestFeedbackFinal|TestWebhookMisc|TestMediaTail|TestChannelTail|TestSkillsTail|TestSkillsWire|TestFeedbackMemories|TestAgentUsageLimit|TestAgentTaskLimit|TestAgentTail|TestAgentAdminFinal|TestWelcome|TestQueueLifecycleFinal|TestAgentCreate|TestAgentEvents|TestAnnounceAudit'
# ok  github.com/Deivisan/OpenBot-Server/go/internal/teamapi  0.411s
GOMAXPROCS=4 go test ./internal/teamapi/ -count=1 -run 'TestRoutExt'
# ok  0.023s
GOMAXPROCS=4 go vet ./internal/teamapi/   # exit 0
```
Mais o dump wave7 (`grep -cx` = 1 para os 5; `uniq -d` vazio). Nenhum teste
novo escrito (lane read-only); os testes de dedup já existentes que sustentam
o veredito: `skills_wire_test.go:128-232` (rota installed-skills exatamente
1×, duas ordens de attach), `chat_history_test.go:85-126` (gate estrito +
veto typed-nil), `feedback_final_test.go:497-512` (`MediaApproval` typed-nil
não anuncia; idempotência).

## Rascunho p/ `docs/go-migration-prompt.md` (Progresso)

> 2026-12-09 (lane dedup_audit, read-only): os 5 duplicados da wave7
> (`chat-history-v1`, `media-approval-choice-v1`, welcome/queue-welcome,
> `installed-skills`, `agent-usage-limit-v1`) não duplicam no wire nem têm
> rota morta no daemon atual — dump 243 mostra cada nome 1×; o duplicado é
> retorno/log de attach e announcer latente com gate divergente. Donos
> únicos definidos (chat-history→WithChatHistoryCapabilities,
> media-approval→WithFeedbackFinalCapabilities, welcomes→agent_create,
> installed-skills→skills_tail, usage-limit→agent_admin_final) com patches
> arquivo:linha em `docs/lanes/dedup_audit.md`. Testes focados de teamapi
> verdes (0.411s). Pendente: coordenador aplicar os flips removidos +
> hardening (dedup em Capabilities/Validate).

## Riscos / divergências honestas

- Árvore móvel: `daemon.go`, `acp/`, `turns/`, `remote/` foram editados por
  lanes irmãs durante a auditoria; linhas do daemon conferidas às
  16:02 -03:00 — revalidar âncoras no ato da patch. `internal/teamapi`
  compilou e testou verde nesse snapshot.
- Detector do brief (`test -d /sys/class/thermal`) acusa "phone" neste PC
  (nproc=16, brief do orquestrador diz PC): segui PC com `GOMAXPROCS=4`.
- Os announcers latentes deletados não têm efeito no daemon atual, mas
  testes unitários os exercitam como API pública (`With*` com seam
  preenchida anuncia sozinho). Aplicar as patches exige atualizar essas
  expectativas — lista por arquivo acima; não é rename de comportamento
  observável no host, é mudança de contrato de API interna.
- `chat-history-v1`: remover o flip do conv_ext torna o veto de
  `chat_history_caps.go:764-775` dependente de o chat_history attach rodar
  *depois* do conv_ext (ordem do daemon hoje). Se um dia rodar antes, o
  conv_ext (gate fraco `!= nil`) voltaria a anunciar com ops typed-nil —
  por isso o veto fica e a ordem deve ser documentada/testada.
- `media-approval-choice-v1`: o swap do feedback_final substitui handlers
  por *pattern* em todas as rotas casadas (`:191-195`), então até uma
  duplicação acidental prévia do rout_ext ficaria funcionalmente viva —
  a ausência de rota morta hoje depende dessa varredura, não de guarda no
  rout_ext (que appenda sem checar, `:218`).
- Nada foi anunciado/removido nesta lane; nenhum produtor novo — é só
  fonte-única de anúncio. Se o coordenador preferir o dono inverso em
  algum item (ex.: usage-limit = settings attach), o custo é simétrico:
  inverter quem mantém o flip, mantendo upsert em todos os demais.
