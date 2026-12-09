---
lane: onepassword
status: done
model: Muse Ember 1.1 Free (opencode-go/muse-ember-1.1-free)
session: ses_da41ce67cffeA9hi69qzyB5kQ6
host: pc
updated: 2026-12-09T14:43:47-03:00
---

# Lane onepassword — `onepassword-connector-v1`

Objetivo: 3 rotas `POST /v1/admin/connectors/onepassword/{status,connect,disconnect}`,
connector autocontido em `go/internal/connectors/` com prefixo `onepassword_`,
driver CLI/HTTP injetável, store em diretório injetável, redaction de token,
erros honestos. Sem editar arquivos existentes; fiação via linhas do coordenador.

## Fontes lidas

- `AGENTS.md`; inventário §connectors linha `onepassword-connector-v1` (MISSING, L6).
- Contrato fork @5221b9a `onepassword-connector-v1.ts`: capability
  `onepassword-connector-v1`; status `{state, vaultNames≤500×1024, loginCount|null,
  error|null≤2000}`; connect `{token≤4096}`; disconnect vazio.
- Bun `route-onepassword-connector.ts`: POST+admin; `wireStatus` (choose-account→
  disconnected; vaultNames/loginCount só quando connected; caps 500/1024/2000);
  status→`refreshLogins`, connect→`connectWithToken`, disconnect→`disconnect`.
- Bun `onepassword-connector-service.ts`: `connectWithToken` valida via client
  (vaults.list + items.list por vault, exige ≥1 vault), persiste selado;
  falha vira `status.error` (200), nunca sucesso falso; retry app-unreachable.
- Bun `onepassword-connector-store.ts`: envelope `{version:1, record:base64(obk1
  JSON{token,accountId,connectedAt})}`, cap 64KiB, arquivo
  `openbot-onepassword-connector-v1.json` (headless `main.ts:499,550`).
- Bun `onepassword-cli-installer.ts` (zip pinado sha256, op 2.39.0) e
  `onepassword-fetch.ts` (roteamento Electron SDK) — ver "Adiados" abaixo.
- Go: `connectors/routes.go` (padrão Route/Admin/handlers), `errors.go`
  (`errInvalid`/`errHost`/`errUnsupported`), `messaging_store.go` +
  `store/obk1.go` (cipher `Seal/Open` compatível com o envelope Bun),
  `teamapi/connectors.go` (`WithConnectors`, flip de anúncio).

## Desenho

- `onepassword_connector.go`: tipos wire, store (interface + file obk1 +
  memory), serviço (Load/Status/Refresh/ConnectWithToken/Disconnect/Connected),
  projeção `wireStatus`, rotas, `WithOnePassword(router, svc)`.
- `onepassword_driver.go`: interface `OnePasswordVaultClient`
  (ListVaults/ListItems) + factory injetável; driver CLI (`op` via runner
  injetável, token só em env `OP_SERVICE_ACCOUNT_TOKEN`, descoberta
  PATH+well-known, versão ≥2.18, retry app-unreachable) e driver HTTP
  Connect (`/v1/vaults/`, Bearer) injetável.
- Capability **não anunciada** por esta lane: sem def no manifest teamapi e
  sem flip. Condição de anúncio no relatório final (coordenador).

## Marco 1 — início (2026-12-09)

Ambiente PC (nproc 16, worktree go). Leitura concluída; implementação a seguir.

## Marco 2 — implementação criada (2026-12-09)

- `onepassword_connector.go`: serviço/store wire/rotas/`WithOnePassword`.
- `onepassword_driver.go`: driver CLI (`op`, env-token, versão ≥2.18,
  retry app-unreachable) + driver HTTP Connect; fakes injetáveis.

## Marco 3 — testes e verificação (2026-12-09)

A árvore real está com WIP não-commitado de lanes paralelas que não
compila (ver "Bloqueio externo"), então a verificação rodou numa cópia
isolada `/tmp/opencode/op-lane-check` = HEAD + somente os 4 arquivos
desta lane (tracked modificados por outras lanes restaurados só na
cópia; nada foi tocado na árvore real):

- `gofmt -l` nos 4 arquivos: limpo.
- `GOMAXPROCS=4 go build ./internal/connectors/`: OK (cópia).
- `GOMAXPROCS=4 go vet ./internal/connectors/`: OK (cópia).
- `GOMAXPROCS=4 go test ./internal/connectors/ -run TestOnePassword -count=1`:
  **ok 1.763s** (cópia). Primeira rodada pegou 1 bug real (sucesso
  retornava `connecting`: `generation++` antes do `finish()`; corrigido
  com `connectSeq`) — depois verde.
- Suíte inteira da package na cópia (`-count=1`, sem `-run`): **ok 5.934s**
  — zero regressão nos testes existentes.
- Árvore real: `go test ./internal/connectors/ -run TestOnePassword`
  **não compila** por arquivos de outras lanes (abaixo); nenhum erro
  atribuído a `onepassword_*`. Re-rodar no gate do orquestrador.

### Bloqueio externo (árvore real, trecho exato)

1. `internal/vault/pm_store.go:233,241` + `pm_store_driver.go:183,214,400`
   (lane pm_store; já corrigido pela lane depois).
2. `internal/connectors/discord_access.go:483:10: invalid operation:
   cannot call ok (variable of type bool): bool is not a function`
   (lane discord_access, estado atual na verificação).

## Implementado vs. adiado

Implementado: 3 rotas admin fiéis ao contrato + `wireStatus` Bun
(choose-account→disconnected; vaultNames/loginCount só connected;
caps 500/1024/2000 UTF-16); connect token-only (trim, ≤4096 UTF-16,
vazio ⇒ 400 `invalid_request`), valida via driver **antes** de
persistir, exige ≥1 vault, falha ⇒ 200 com `status.error` classificado
(token-rejected, rate-limit, unreachable, CLI-absent,
app-unreachable, no-vault, unexpected redigido) e **não** persiste nem
derruba conexão anterior; disconnect limpa selado+memória (sem
revogação server-side, paridade Bun); store obk1 envelope
`{version:1, record}` byte-compatível com o Bun nos dois sentidos;
driver CLI (`op` descoberto em PATH+well-known, versão ≥2.18, token só
em env `OP_SERVICE_ACCOUNT_TOKEN`, argv limpo, retry app-unreachable
3× exponencial de 250ms) e driver HTTP Connect (`/v1/vaults/`,
Bearer) injetáveis; `Connected()`/`Status()` públicos como seam para
as lanes de password-managers.

Adiados (condição de ativação): installer do CLI `op` (zip pinado
sha256 + extração — sem dep zip nova em `go.mod` nesta lane; ativar
quando o device alvo não tiver `op`); fluxo Electron
`connect({accountId})` (criar vault/service-account via CLI+app) e
`secretFor/loginsFor` do browser vault (lanes
password-managers/browser-secret-vault); listeners `onChanged` (sem
consumidor wire); refresh do índice em background (Bun) — aqui o
status aguarda o rebuild quando stale ≥30s (divergência de latência,
documentada no código).

## Linhas do coordenador (fiação, âncoras na árvore atual)

1. `go/internal/connectors/routes.go` — struct `Service` (≈l.15-20):
   adicionar campo `OnePassword *OnePasswordConnectorService`. E em
   `Routes()` (≈l.61), trocar
   `}, append(whatsappCapsExtraRoutes(svc.WhatsApp), WhatsAppStatusRoutes(svc.WhatsApp)...)...)`
   por
   `}, append(append(whatsappCapsExtraRoutes(svc.WhatsApp), WhatsAppStatusRoutes(svc.WhatsApp)...), OnePasswordRoutes(svc.OnePassword)...)...)`.
   Handlers com campo nil respondem 400 honesto (`errUnsupported`).
   Alternativa sem tocar `Routes()`: `connectors.WithOnePassword(d.router, svc)` no daemon.
2. `go/internal/daemon/daemon.go` — em `newConnectors` (âncora
   `registry.CredentialStore = connectors.NewFileMessagingCredentialStore(cipher, userData)`):
   ```go
   onePassword := connectors.NewOnePasswordConnectorService(connectors.OnePasswordOptions{
       Store: connectors.NewFileOnePasswordStore(cipher, userData),
   })
   ```
   e no retorno `&connectors.Service{...}`: `OnePassword: onePassword,`.
   Factory nil ⇒ driver CLI default. Após o `svc.GitHub.Load` (≈l.290):
   ```go
   if err := svc.OnePassword.Load(context.Background()); err != nil {
       d.logf("daemon: onepassword token did not load: %v", err)
   }
   ```
3. `go/internal/teamapi/teamapi.go` — após o def `whatsapp-connector-v1`
   (≈l.610-628), antes do def `push-notifications-v1`: adicionar def
   `onepassword-connector-v1` com as 3 RouteRefs POST e `Announced: false`.
4. `go/internal/teamapi/connectors.go` (≈l.26) — **condição de anúncio**:
   esta lane NÃO anuncia a capability. O flip
   (`|| r.defs[i].Name == "onepassword-connector-v1"`) só deve entrar
   quando o factory default conseguir conectar no device alvo
   (`op` do sistema presente) ou quando o coordenador injetar o driver
   HTTP Connect; recomendado flip gated estilo
   `WithWhatsAppExtraCapabilities`. O Bun anuncia na existência do
   objeto porque ships installer gerenciado — adiado aqui (ver acima).

## Riscos/divergências honestos

- Shapes JSON do `op` real (vault `name` vs `title`; categoria
  `LOGIN`) normalizados tolerantes, mas **não** smoke-testados contra
  binário real (hermético por desenho; fake runner cobre o contrato).
- Refresh síncrono no status pode adicionar latência quando o índice
  está stale (Bun: background); limitado pelo ctx do request.
- Driver HTTP Connect usa credencial Connect (≠ service-account):
  token errado ⇒ 401 honesto; é driver alternativo, default é o CLI.
- Truncamento UTF-16 descarta rune astral na fronteira (JS `slice`
  partiria o surrogate pair) — divergência menor e segura.
- Capability **não anunciada** por esta lane (ver condição no item 4).

## Rascunho para `docs/go-migration-prompt.md` (Progresso)

- `onepassword-connector-v1` (L6): connector Go autocontido em
  `internal/connectors/onepassword_{connector,driver}.go` — 3 rotas
  admin (status/connect/disconnect) fiéis ao contrato 5221b9a, store
  obk1 envelope-compatível com o Bun
  (`openbot-onepassword-connector-v1.json`), drivers CLI (`op`
  injetável, token só em env, versão ≥2.18) e HTTP Connect injetáveis,
  erros honestos sem sucesso falso e redaction total do token. Testes
  herméticos verdes em cópia isolada (build/vet/test focados + suíte
  da package); árvore real aguarda lanes paralelas para o gate.
  Capability NÃO anunciada: falta def no manifest teamapi + flip gated
  na presença do driver (installer do CLI adiado — sem `op` no device
  o connect falha honestamente).

## Adiados (com condição de ativação)

- Installer do CLI `op` (download zip sha256-pinado + extração): produtor
  Bun/Electron; sem dependência zip nova em `go.mod` nesta lane. Ativação:
  coordenador portar installer quando o device alvo precisar do binário
  gerenciado; até lá o driver CLI exige `op` do sistema/PATH (ausência ⇒
  erro honesto, nunca sucesso).
- Fluxo Electron `connect({accountId})` (criar vault/service-account via
  CLI+app) e `secretFor/loginsFor` (browser vault): fora do contrato wire
  headless (3 rotas token). Ativação: lanes password-managers/browser-secret.
