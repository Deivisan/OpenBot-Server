---
lane: whatsapp_agent
status: done
model: Muse Ember 1.1 Free (opencode-go/muse-ember-1.1-free)
session: ses_da41ce668ffdqf0EZN4qqcPVFG
host: pc
updated: 2026-12-09T14:42:33-03:00
---

# Lane whatsapp_agent — whatsapp-agent-connector-v1

## Arquivos criados

- `go/internal/connectors/whatsapp_agent_connector.go` — serviço
  `WhatsAppAgentService` (overview/connect/disconnect espelhando o produtor
  Bun), driver seam `WhatsAppAgentProbeFace` + probe HTTP real
  `WhatsAppAgentHTTPProbe` (Cloud API `/agent/v1/updates`), handlers,
  `WhatsAppAgentRoutes(...)` e `WithWhatsAppAgent(router, svc)`.
- `go/internal/connectors/whatsapp_agent_connector_test.go` — testes
  herméticos com fake probe/agent/store + probe HTTP contra httptest loopback.
- `docs/lanes/whatsapp_agent.md` — este relatório.

Nenhum arquivo existente editado.

## Implementado vs. bloqueado (evidência do fork @ `5221b9a`)

Achado central: whatsapp-agent **não é** o whatsmeow/link-number
(`whatsapp_engine.go`, plataforma `whatsapp`). É a WhatsApp Cloud API
"Agent": token Bearer, probe/poll `GET /agent/v1/updates`, workspaceId
`wa-<sha256(token)[:24]>`, limite 5. Paths Bun reais (brief trocou o
prefixo): `src/backend/messaging/whatsapp-agent/{whatsapp-agent-api,
whatsapp-agent-driver}.ts`, produtor
`src/backend/messaging/messaging-service.ts:542-649`, rota
`src/main/team-api/route-whatsapp-agent-connector.ts:23-42`, parse
`src/main/ipc/messaging-inputs.ts:121-133`.

Implementado (fiel ao Bun):
- overview `{connections}` com shape `MessagingConnection` (platform
  `whatsapp-agent`), filtro de credencial salva, estado honesto
  (`connecting` sem transporte; `paused` se desabilitado); vazio = 200
  `{connections:[]}`, nunca 500.
- connect: ordem Bun — driver/lookup (unsupported 400) → agente existe
  (nome trim, cap 256 UTF-16, vazio=`WhatsApp`) → target (mesmo token >
  `replaceWorkspaceId` existente > hash) → limite 5 sobre os *outros* →
  probe **antes** de salvar (refused × unreachable distintos, textos EN
  i18n verbatim) → sela credenciais nas chaves Bun
  (`whatsappAgentToken/WorkspaceId/chatTitle/Offset/OwnerId` +
  extras Go `workspaceName/orchestratorAgentId`) no
  `MessagingCredentialStore` existente → memória. Falha de probe não
  muta nada; falha do store = 500 `host_error` sem meia-conexão.
- disconnect: credenciais primeiro (falha aborta, 500), depois memória;
  desconhecido = 404 com texto Bun `whatsappNotConnected`.
- token: validação `^[\x21-\x7e]{16,2048}$` pós-trim; comparação
  same-token em tempo constante; nunca em log (só a classe mapeada —
  teste injeta token no erro do fake e assina o log), resposta ou erro.
- `Load` restaura registros Bun/Go do credential store.

Bloqueado/adiado (honesto):
- **Polling/ingress do Cloud API** (`WhatsAppAgentTransport` Bun:
  updates loop → turns): não existe produtor Go; sem ele as mensagens
  não chegam e o estado fica `connecting`. É lane futura; condição de
  ativação = transport producer + fiação abaixo.
- **Anúncio**: NÃO anunciado (manifest é do coordenador em `teamapi`,
  e anunciar sem transport venderia entrega que o host não faz).
  `WithWhatsAppAgent` só anexa rotas e retorna nil de propósito.

## Linhas do coordenador (exatas)

1. `go/internal/connectors/routes.go:18` (struct `Service`, após
   `WhatsApp: *WhatsAppEngineAdapter`): adicionar
   `WhatsAppAgent *WhatsAppAgentService`.
2. `go/internal/connectors/routes.go:61`: trocar
   `}, whatsappCapsExtraRoutes(svc.WhatsApp)...)` por
   `}, append(whatsappCapsExtraRoutes(svc.WhatsApp), WhatsAppAgentRoutes(svc.WhatsAppAgent)...)...)`.
   (Alternativa ao item 1–2: manter `Routes` como está e chamar
   `connectors.WithWhatsAppAgent(d.router, svc.WhatsAppAgent)` no daemon
   após `WithConnectors` — rotas anexadas direto, nada anunciado.)
3. `go/internal/daemon/daemon.go`, no bloco após `:290`
   (`svc.Messaging.Load`) e antes de `:301` (`WithConnectors`):
   ```go
   svc.WhatsAppAgent = connectors.NewWhatsAppAgentService(connectors.WhatsAppAgentOptions{
       Driver:      connectors.NewWhatsAppAgentHTTPProbe("", nil),
       Credentials: svc.Messaging.CredentialStore,
       AgentName: func(ctx context.Context, id string) (string, bool) {
           raw, err := d.sqlStore.ListAgents(ctx) // decodificar {id,name} de cada item
           ...
       },
       Logf: d.logf,
   })
   if err := svc.WhatsAppAgent.Load(context.Background()); err != nil {
       d.logf("daemon: whatsapp-agent credentials did not load: %v", err)
   }
   ```
4. Novo `go/internal/teamapi/whatsapp_agent_caps.go` (espelhar
   `whatsapp_caps.go`): `WhatsAppAgentCapability = "whatsapp-agent-connector-v1"`,
   refs POST overview/connect/disconnect, método
   `WithWhatsAppAgentCapabilities(announce bool) []string` com
   `ensureCapabilityDefLocked` + `setAnnouncedLocked` só se `announce`.
   Chamar no daemon após `:301` com `announce=false` até existir o
   polling transport; `announce=true` só com probe real **e** transport.
   Sem o def, `Router.Validate` não conhece a capability (rotas servem
   mesmo assim, late `Capability` label é só o guard).

## Testes executados

Worktree real está **bloqueado por arquivos untracked de outra lane**
(`go/internal/vault/pm_store.go`, `pm_store_driver.go` — erros de
compile alheios; `connectors → teamapi → vault`). Nada foi tocado neles.
Verificação em cópia isolada `/tmp/opencode/wa-go` (cópia de `go/` sem
os untracked de outras lanes; meus 2 arquivos presentes), depois apagada:

```sh
GOMAXPROCS=4 go build ./internal/connectors   # OK (exit 0)
GOMAXPROCS=4 go vet ./internal/connectors     # OK (sem saída)
GOMAXPROCS=4 go test ./internal/connectors -run WhatsAppAgent -count=1 -v
# PASS — TestWhatsAppAgentOverviewEmptyHonest, ConnectShapeAndOverview,
# ConnectErrors (7 subtestes), Limit, ReplaceAndSameToken, Disconnect,
# StoreFailureKeepsState, LoadRestores, RoutesTable, HTTPProbe
# ok .../internal/connectors 0.008s
```

No worktree, `GOMAXPROCS=4 go build ./internal/connectors` falha **só**
com os 5 erros de `internal/vault/pm_store*.go` citados acima (evidência
de que não é desta lane). `gofmt -l` nos meus dois arquivos: limpo.

## Rascunho para `docs/go-migration-prompt.md` (Progresso)

> whatsapp-agent-connector-v1 (L6): serviço das 3 rotas sobre driver
> injetável em `connectors/whatsapp_agent_connector.go` — probe HTTP real
> da Cloud API (`/agent/v1/updates`), mesmo-token/replace/hash de
> workspace, limite 5, credenciais seladas nas chaves Bun, estado honesto
> `connecting`; polling transport Go ainda não existe, capability NÃO
> anunciada (fiação do coordenador registrada em
> `docs/lanes/whatsapp_agent.md`).

## Riscos/divergências honestas

- Rotear token Cloud API pelo engine whatsmeow (brief) fabricaria
  produtor: recusado com evidência; o seam é o probe + store existentes.
- Sem polling transport, connect grava credencial válida e o overview diz
  `connecting` para sempre — correto, mas não anuncia até o transport.
- `orchestratorAgentId/workspaceName` moram nos valores selados (Go
  extra); Bun os guarda na row de conexão — restore Bun lê as chaves Bun,
  mas um boot Bun sobre credenciais Go escritas por esta lane veria
  token/workspace/chatTitle (suficiente para o driver) e não os extras.
- `BotUserID` sai `null` (contrato permite); o `identify()` Bun reporta
  `"agent"` só com transporte vivo.
- Status Go: refused/agent/limite = `invalid_request` 400, unreachable/
  sem-driver = `unsupported` 400, store = `host_error` 500 (padrão das
  lanes connectors; textos Bun verbatim).
- Ambiente: brief diz PC e `nproc`=16, mas `/sys/class/thermal` existe
  (detector ingênuo diria phone) — segui o brief e compilei focado.
