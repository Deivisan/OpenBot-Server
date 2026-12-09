---
lane: webhooks_misc
status: done
model: Muse Ember 1.1 Free
session: unknown
host: pc
updated: 2026-12-09T15:45:00-03:00
---

# Lane webhooks_misc

Objetivo: fechar `webhook-domain-v1`, `webhook-sender-secret-v1`,
`webhook-agent-secret-v1`, `webhook-tests-v1` e `media-approval-choice-v1`.
Apenas arquivos novos `go/internal/teamapi/webhooks_misc_*`.

## Descoberta central (evidência)

A maquinaria das 4 capabilities webhook JÁ existia (lane anterior):
`internal/routines/webhook.go` (WebhookStore — segredos selados com cipher
de userData, `SetWebhookSecret` com trim + padrão Bun
`SENDER_SECRET_PATTERN` `^[\x21-\x7e]{16,1024}$`, `GiveSecretToAgent`
recusa sem agent-keys, `SendWebhookTest` sem executor → 400 honesto),
`internal/routines/webhook_domain.go` (FileWebhookDomainStore no arquivo
Bun `openbot-webhook-domain-v1.json` + checker HTTP real),
`teamapi/webhooks.go` (`WebhookRoutes`/`WebhookCapabilities` com gates
executor/keys) + testes herméticos. O que faltava era a FIACÃO no daemon:
`WebhookRoutes` nunca era chamado; o `webhookStore` do daemon.go era local
e descartado; `media-approval-choice-v1` nunca recebia
`RoutExtDeps.MediaApproval`. Esta lane entrega o attach único
`WithWebhookMiscCapabilities` + stores persistentes em userData, sem
duplicar handlers (reusa `WebhookRoutes`; media segue no `rout_ext.go`).

## Arquivos criados

- `go/internal/teamapi/webhooks_misc_caps.go` — `WithWebhookMiscCapabilities`
  (anexa rotas do `WebhookRoutes` sem duplicar, assegura os 5 defs do
  manifesto, anuncia só com produtor real), `WebhookMiscDeps`,
  `WebhookMiscSenderSecretValid` (espelho do padrão Bun; nunca loga/retorna
  o segredo), refs/ordem do contrato.
- `go/internal/teamapi/webhooks_misc_store.go` — `WebhookMiscDomainInDir`
  (domain file em userData, checker injetável), `WebhookMiscCreditAsksMutedStore`
  (`openbot-credit-asks-muted-v1.json`, shape `{version:1,members:[]}` do Bun)
  e `WebhookMiscMediaMuted` (par muted/read+set do
  `RoutExtMediaApprovalSource` com semântica `creditAsksControl`: admin flipa
  `askWhenBlocked` global; membro flipa a própria entrada).
- `go/internal/teamapi/webhooks_misc_test.go` — testes herméticos (abaixo).
- `docs/lanes/webhooks_misc.md` — este relatório.

## Implementado vs bloqueado

Implementado e testado:

- Attach idempotente com gates de anúncio reutilizando
  `WebhookCapabilities`: store→`webhook-sender-secret-v1`;
  executor→`webhook-tests-v1`; agent keys→`webhook-agent-secret-v1`;
  domain service→`webhook-domain-v1`. Sem executor, a rota de teste
  responde o 400 honesto do store e a capability NÃO anuncia; sem keys,
  give recusa antes de rotacionar e NÃO anuncia.
- `media-approval-choice-v1`: anuncia SOMENTE com
  `deps.MediaApproval != nil` E as 5 rotas do rout_ext já registradas
  (WithRoutExt antes). Sem registry: rotas servem 400 honesto (rout_ext),
  capability não anunciada. `WebhookMiscMediaMuted` cobre só a metade
  "preference" (muted) — o produtor pending-offer/hold NÃO existe no Go
  (sem gateway credit-media nem registry de aprovação de mídia), então
  NÃO anunciei media-approval-choice-v1 hoje.
- Store persistente de domínio em userData (TempDir nos testes; reload
  entre instâncias; arquivo corrompido → default null; sem checker,
  domínio novo → 400 honesto sem salvar).
- Validação de segredo do sender (padrão Bun) espelhada em
  `WebhookMiscSenderSecretValid`; a autoridade continua no store
  (`routines.SetWebhookSecret`). Segredo nunca em resposta (assertado).

Bloqueado/adiado (honesto):

- `webhook-agent-secret-v1` anunciada: depende de produtor real de
  chaves de agente (`routines.WebhookAgentKeys`) — só existe fake de
  teste. Hoje o daemon passa `nil` → não anuncia.
- `media-approval-choice-v1` anunciada: sem registry/produtor de
  ofertas de mídia no Go. O seam está pronto (`WebhookMiscMediaMuted`
  + gates); falta o registry pending/hold.
- Checker de domínio com probe real: `HTTPWebhookDomainChecker` existe;
  fiação com `nil` mantém update de domínio novo em 400 honesto até um
  deploy que passe nas probes 415/401 (decisão do coordenador).

## Anunciadas / não anunciadas (após fiação do coordenador, estado atual)

| Capability | Anuncia hoje? | Por quê |
|---|---|---|
| webhook-domain-v1 | SIM (com Domain) | store em arquivo real; get/clear funcionam; novo domínio exige checker |
| webhook-sender-secret-v1 | SIM (com Store) | store real selando segredos |
| webhook-tests-v1 | SIM se executor; NÃO sem | sender real = executor; sem ele, 400 honesto e sem anúncio |
| webhook-agent-secret-v1 | NÃO | sem produtor de agent keys no daemon (nil) |
| media-approval-choice-v1 | NÃO | sem registry de aprovação de mídia |

## Linhas do coordenador (daemon.go; daemon/events.go: nenhuma mudança)

Âncoras por snippet (arquivo tinha edição concorrente; conferidas em
2026-12-09 ~15:40, linhas 434-441 e 834-839).

**B — webhooks (fazer já).** Antes (daemon.go, bloco do cipher ~L834):
```go
		webhookStore := routines.NewWebhookStore(d.routines, cipher, nil, d.turns, d.emitRoutinesChanged)
		tester := teamapi.NewRoutinesEventTester(d.scheduler, webhookStore)
		d.router.WithEventsRoutines(teamapi.EventsRoutinesDeps{
			Webhooks: webhookStore, Schedules: d.routines, Tester: tester,
		})
	}
```
Depois (adicionar antes do `}`):
```go
		webhookStore := routines.NewWebhookStore(d.routines, cipher, nil, d.turns, d.emitRoutinesChanged)
		tester := teamapi.NewRoutinesEventTester(d.scheduler, webhookStore)
		d.router.WithEventsRoutines(teamapi.EventsRoutinesDeps{
			Webhooks: webhookStore, Schedules: d.routines, Tester: tester,
		})
		webhookDomain := teamapi.WebhookMiscDomainInDir(userData, nil)
		if announced := d.router.WithWebhookMiscCapabilities(teamapi.WebhookMiscDeps{
			Store: webhookStore, Domain: webhookDomain,
		}); len(announced) > 0 {
			d.logf("daemon: webhooks_misc capabilities announced: %v", announced)
		}
	}
```
Efeito: anuncia sender-secret + tests (executor `d.turns`) + domain.
Opcional: `nil` → `routines.HTTPWebhookDomainChecker{}` só quando o
deploy passar nas probes. Futuro: trocar o `nil` de keys em
`NewWebhookStore` por produtor real → agent-secret anuncia sozinha.

**A — media (condicional, só com registry real).** No bloco
`WithRoutExt` (~L434), adicionar `MediaApproval: <registry>,` ao
`RoutExtDeps` E o mesmo valor em `WebhookMiscDeps.MediaApproval`
(linha B). Hoje: omitir os dois (sem produtor, não anunciar).

## Testes executados (PC, focados)

```
gofmt -w webhooks_misc_*.go
GOMAXPROCS=4 go build ./internal/teamapi        # ok
GOMAXPROCS=4 go vet ./internal/teamapi          # ok
GOMAXPROCS=4 go test ./internal/teamapi -run TestWebhookMisc -count=1
  ok github.com/Deivisan/OpenBot-Server/go/internal/teamapi 0.014s
  (9 testes: SenderSecretValid[10 sub], AttachWithFullProducers,
   TestsUnannouncedWithoutExecutor, AgentSecretUnannouncedWithoutKeys,
   NilDepsAttachesNothing, AttachIdempotent,
   MediaAnnouncementGatedOnRegistry, DomainStorePersistsInDir,
   CreditAsksMuted)
GOMAXPROCS=4 go test ./internal/teamapi -run 'TestWebhook|TestRoutExt' -count=1
  ok ... 0.048s   # vizinhos pré-existentes, sem regressão
```
Herméticos: t.TempDir(), SQLite temporário, fakes existentes do pacote,
zero rede, zero segredo real (segredo de teste descartável, assertado
ausente das respostas).

## Rascunho para docs/go-migration-prompt.md (Progresso)

> Lane webhooks_misc: attach `WithWebhookMiscCapabilities` + stores
> persistentes (domínio em userData, credit-asks muted) fecham
> webhook-domain-v1, webhook-sender-secret-v1 e webhook-tests-v1
> (anunciadas com produtor real após fiação de 1 bloco no daemon).
> webhook-agent-secret-v1 aguarda produtor de agent keys;
> media-approval-choice-v1 aguarda o registry de aprovação de mídia
> (só a preferência muted foi implementada). Testes focados verdes.

## Riscos/divergências honestas

- Roteamento: handlers são os do `webhooks.go` pré-existente (não
  reescritos); divergências deles (ex.: owner channel → 404) são as
  já documentadas lá.
- `WebhookMiscSenderSecretValid` duplica a regra do store por desenho
  (espelho para a camada attach); a autoridade é o store. Se o padrão
  Bun mudar, atualizar os dois.
- Muted de membro com id vazio: leitura responde false; escrita erra
  (Bun gravaria "" na lista — divergência deliberada documentada no
  store: nenhuma identidade roteável produz id vazio com significado).
- Ordem de attach importa para media (WithRoutExt antes); documentado
  e testado. Sem registry, anunciar é impossível por construção.
