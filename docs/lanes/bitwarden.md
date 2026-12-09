---
lane: bitwarden
status: done
model: muse-ember-1.1-free
session: ses_da41ce66affduRQ2VLB9GNhzCn
host: pc
updated: 2026-12-09T17:45:09Z
---

# Lane bitwarden — bitwarden-connector-v1 (L6)

Objetivo: 3 rotas POST `/v1/admin/connectors/bitwarden/{status,connect,disconnect}`,
connector autocontido em `go/internal/connectors/bitwarden_*.go`, sem editar arquivos existentes.

## Fontes lidas

- `AGENTS.md`; `docs/go-parity-inventory.md` §L6 linha 383 (bitwarden MISSING, announced no Bun).
- Contrato (fork @5221b9a): `packages/contracts/src/team-protocol/bitwarden-connector-v1.ts`
  — capability `bitwarden-connector-v1`; limits URL 2048 / key 256 / password 1024 (UTF-16);
  status `{state, serverUrl|null, error|null}`; connect `{serverUrl, clientId, clientSecret, masterPassword}`.
- Bun: `route-bitwarden-connector.ts` (requireAdmin; 400 sem connector/capability;
  wireStatus connecting>connected>disconnected, cortes URL 2048 / erro 2000),
  `bitwarden-connector-service.ts` (connectWithApiKey assíncrono; unlock status→config server→
  login --apikey→unlock --passwordenv BW_PASSWORD --raw (retry 1x KeyIdBackfill)→sync→list folders
  exigindo exatamente 1 pasta "Shared with OpenBot"; store gravado só se attempt atual;
  falha: erro por etapa, sessão dropada, dataDir removido), `bitwarden-connector-store.ts`
  (envelope `{version:1, record:"<base64 obk1>"}` 64KiB), `bitwarden-cli-installer.ts` (download
  versionado+sha256 — adiado, seam), i18n EN `error/connector.ts:83-102` (textos reutilizados verbatim).
- Padrão Go: `connectors/routes.go` (`stringField` UTF-16, `emptyBody`, `ok`), `errors.go`,
  `github_service.go`/`messaging_store.go` (store sealed obk1 em diretório injetável),
  `whatsapp_caps.go` (`Admin:true`), `teamapi/connectors.go` + `whatsapp_caps.go` (anúncio via def).

## Arquivos criados

- `go/internal/connectors/bitwarden_connector.go` — `BitwardenService` (Status/Load/Connect async/
  Disconnect/Shutdown), validação de `serverAddress` (https, sem userinfo/query, porta 443 normalizada,
  trailing-slash removido), sequência CLI do Bun, textos vernaculares por etapa, redação+truncado UTF-16
  (2000), rotas POST Admin (`BitwardenRoutes`) e helper `WithBitwarden(router, svc)` (anexa, NÃO anuncia).
- `go/internal/connectors/bitwarden_store.go` — `BitwardenConnectorRecord` (campos do Bun),
  `BitwardenStore` (Load/Save/Clear), `MemoryBitwardenStore` e `FileBitwardenStore` sealed obk1 0600
  em `<dir>/openbot-bitwarden-connector-v1.json`, byte-compatível com o Bun (64KiB cap, versão 1).
- `go/internal/connectors/bitwarden_cli.go` — driver injetável `BitwardenCLI` (Find/Run) +
  seam opcional `BitwardenCLIInstaller`; `ExecBitwardenCLI` real (finder PATH+/opt/homebrew/bin+
  /usr/local/bin executável; runner `exec.CommandContext` sem shell, env allowlist+
  `BITWARDENCLI_INTERACTIVE=false`, timeout 30s, stdout cap 8MiB, stderr só classificado
  backfill/outdated — nunca devolvido/logado). Segredos só em env por chamada, nunca argv.
- `go/internal/connectors/bitwarden_connector_test.go` — fake driver roteirizado (sem bw real, sem rede),
  cipher real em `t.TempDir()`; cobre: serverAddress (12 casos), tabela de rotas, disconnected vazio,
  input inválido (200+hostInput, zero chamadas CLI, sem gravar), sucesso com gate (connecting→connected,
  sequência/env/segredo-fora-de-argv, arquivo sealed sem plaintext, round-trip), skip de login quando já
  configurado, 8 falhas (signIn/outdated/unlock/vazia/pasta 0-2-null/status; dataDir removido, store vazio,
  erro sem segredo), retry KeyIdBackfill, CLI ausente honesto, seam installer (ok/falha), disconnect
  (limpa store+arquivo+dataDir; durante connecting não grava), input inválido mantém conexão (paridade Bun),
  Load restaura/corrompido, handlers (empty-body, missing→400, over-limit→400, fluxo completo),
  redact/truncate UTF-16, memory store, nil-service honesto, finder real sem bw.

## Implementado vs adiado/bloqueado

- Implementado: status/connect/disconnect fiéis ao Bun (connect valida síncrono → `connecting` →
  goroutine com contexto próprio → `connected` só após pasta única "Shared with OpenBot" e store sealed;
  falha → texto vernacular por etapa + cleanup; disconnect cancela, aguarda, limpa store+dataDir).
  Erros honestos: campo ausente/tipo/limite → 400 `invalid_request` (codec); presente mas inválido →
  200 `disconnected`+hostInput (paridade Bun); CLI ausente → `status.error`=texto cliMissing.
- Adiado (seam pronto, sem produtor): installer gerenciado (download do zip pinado 2026.11.1+sha256,
  `bitwarden-cli-installer.ts`) — condição: coordenador portar `managedBitwardenCli` (HTTP injetável +
  extract-zip 1 arquivo + rename atômico + `--version` check) e injetar em `svc.Installer`.
  Busca via login shell do finder também adiada (host headless sem produtor; seam é o próprio `Find`).
  Vault reads (`loginsFor`/`secretFor` do `PasswordVault` Bun) fora desta capability — não portados.
- Anúncio: NENHUM nesta lane (nem `Announced=true` em lugar algum). `WithBitwarden` anexa rotas via
  `AddRoutes` e não anuncia. Condição de anúncio (coordenador): serviço construído no daemon com driver
  exec real (gate Bun: service object existe → anuncia; bw ausente é estado runtime honesto, não ausência
  de produtor — status e connect têm produtor real). Sem fiação: rotas 404, capability não anunciada.

## Linhas do coordenador (exatas)

1. NOVO `go/internal/teamapi/bitwarden_connector.go` (método em `*Router` só pode nascer neste package;
   espelha `whatsapp_caps.go:91` `WithWhatsAppExtraCapabilities`; helpers `ensureCapabilityDefLocked`
   em `agent_settings_routes.go:43` e `setAnnouncedLocked` em `admin.go:157`):
   const `BitwardenConnectorCapability = "bitwarden-connector-v1"`, refs das 3 rotas POST, e
   `func (r *Router) WithBitwarden(producerPresent bool) []string` que declara a def (unannounced),
   faz `setAnnouncedLocked` só se `producerPresent`, e retorna o nome anunciado.
2. `go/internal/daemon/daemon.go:74` (após `connectors *connectors.Service`): campo
   `bitwarden *connectors.BitwardenService`.
3. `go/internal/daemon/daemon.go:301` (após `d.router.WithConnectors(connectors.Routes(svc))`):
   ```go
   if cipher, cerr := store.EnsureCipher(store.KeyPath(userData)); cerr != nil {
       d.logf("daemon: bitwarden unavailable: %v", cerr)
   } else {
       bw := connectors.NewBitwardenService(nil, connectors.NewFileBitwardenStore(cipher, userData),
           filepath.Join(userData, "provider-state", "bitwarden-host"))
       d.bitwarden = bw
       connectors.WithBitwarden(d.router, bw)
       d.router.WithBitwarden(true)
       if err := bw.Load(context.Background()); err != nil {
           d.logf("daemon: bitwarden record did not load: %v", err)
       }
   }
   ```
   (`filepath`/`context`/`store` já importados; `nil` driver = `ExecBitwardenCLI` real.)
4. `go/internal/daemon/daemon.go` Close (~linha 822, após `d.shutdownWhatsAppEngine()`):
   `if d.bitwarden != nil { d.bitwarden.Shutdown() }`.
5. Docs (coordenador): `docs/go-parity-inventory.md:383` bitwarden MISSING→DONE e `:634` remover da lista
   MISSING do §8, somente no mesmo ato do anúncio (passo 1 com `producerPresent=true`).

## Testes executados (PC, focados)

```
cd go && gofmt -l <4 arquivos>                 # sem saída (limpo)
GOMAXPROCS=4 go build ./internal/connectors   # ok (após WIP alheio de pm_store/discord_access estabilizar)
GOMAXPROCS=4 go vet ./internal/connectors     # ok
GOMAXPROCS=4 go test ./internal/connectors -run 'TestBitwarden' -count=1        # ok 0.177s
GOMAXPROCS=4 go test ./internal/connectors -run 'TestBitwarden' -count=1 -race  # ok 1.215s (em cópia isolada)
```
Nota: durante a lane, builds no worktree quebraram 2× por WIP de outras lanes no mesmo package
(`internal/vault/pm_store*.go`, `discord_access.go`); nada foi tocado nelas — verificação inicial em
cópia isolada em /tmp (mesmos arquivos, vault sem o WIP) e reexecução final no worktree real, verde.

## Rascunho p/ docs/go-migration-prompt.md (Progresso)

> L6 bitwarden-connector-v1: connector autocontido em `connectors/bitwarden_*.go` (status/connect/
> disconnect Admin, unlock CLI assíncrono estilo Bun, store sealed Bun-compatível, driver exec injetável,
> installer como seam). Testes herméticos verdes (`-race` incluso). Pendente só fiação do coordenador
> (def+anúncio gated no driver real, saver no daemon) e, depois, installer gerenciado do bw.

## Riscos/divergências honestas

- Finder-miss surfaceia o texto cliMissing em `status.error`; o Bun host-fold genérico daria hostFailed
  (o cliMissing do Bun só aparece no fluxo session-key desktop). Escolha deliberada do brief ("erros
  honestos quando o CLI não existe") e documentada no código.
- Campo presente-mas-vazio → 200+hostInput (Bun); campo ausente → 400 (codec/contracts de outras rotas Go).
  Se o app depende do 200 nesses casos, é ajuste de 1 linha no handler.
- Sem installer, host sem `bw` instalado nunca conecta (honesto, mas anúncio depende de o coordenador
  aceitar esse gate ou portar o installer antes de anunciar).
- `Load` não seta `status.error` em arquivo corrompido (paridade Bun: só warn); daemon loga o retorno.
- Connect assíncrono: trocar por síncrono mudaria o contrato observável (`connecting` intermediário);
  mantido o fork do Bun com geração de attempt (disconnect/connect subsequente nunca grava obsoleto).
