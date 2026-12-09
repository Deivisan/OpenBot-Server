---
lane: agent_marketplace
status: done
model: muse-ember-1.1-free
session: ses_da3f6c0deffe1UM22czHSZwdF9
host: pc
updated: 2026-12-09T18:24:09Z
---

# Lane agent_marketplace — relatório

Objetivo: producers concretos para `extras.AgentCreator`, `extras.Publisher`,
`extras.Installer`, `teamapi.AgentMarketplaceUpdater` e `extras.HermesCreator`
sobre `extras/import.go`/`service.go`/staged store + `AgentCreateService`
(lane agent_create), sem editar arquivos existentes; helper
`AgentMarketplaceWiring` + `Attach`.

## Início (2026-12-09)

- Host: brief manda PC (nproc=16) → compila/testa focado com GOMAXPROCS=4
  (`/sys/class/thermal` existe neste PC; vale o brief).
- Lido: AGENTS.md, `docs/lanes/agent_tail.md`, `docs/lanes/announce_audit.md`,
  contratos no fork @5221b9a (`agent-import-v1/v2`, `agent-install-v1`,
  `agent-publish-v1`, `agent-update-v1`, `hermes-import-v1`),
  `go/internal/extras/{import,service,templates,extras,store}.go`,
  `go/internal/teamapi/{agent_tail_caps,announce_audit_caps,agent_create,
  agent_create_attach_wiring,agent_access_defaults,agent_access_routes,
  channels_store}.go`, `go/internal/daemon/admin.go`.
- Skills: golang-how-to, golang-database, golang-testing, golang-security.

## Achados (evidência)

- `agent_tail_caps.go`/`announce_audit_caps.go`: os 6 caps ficam
  unannounced hoje só por produtores nil — os gates já leem os campos
  vivos do `extras.Service` (`Creator`, `HermesCreator`, `Publisher`,
  `Installer`+`Gate.Open()`) e o seam `AgentMarketplaceUpdater`. Basta
  ligar produtores reais e re-chamar um dos attaches.
- Import (fork): `AgentImportService.importAgent/importChannel` cria
  profile via `createAgentProfile` (avatarSeed `<key>-<uuid>`), copia
  files/skills/routines/memories do arquivo e faz rollback com
  `deleteAgent`/`deleteChannel` em falha. No Go, o staged store guarda
  só o PREVIEW (`StagedImportsStore.Put(preview)`) — o payload do zip
  não sobrevive ao stage. Logo o `AgentCreator` desta lane cria o
  profile real (linha + workspace + thread inicial via
  `AgentCreateStore`) e canais via `ChannelStore.Save` com o mapa
  key→agentId do mesmo apply; files/skills/routines/memories do
  arquivo NÃO são restaurados (divergência documentada, depende do
  staged store reter o arquivo — lane extras).
- Hermes (fork): `HermesImportService` usa links file
  `openbot-hermes-imports-v1.json` (`{version:1, links:{dir:agentId}}`)
  para re-import atualizar em vez de duplicar; instruções vêm do
  SOUL.md; secrets/terminal/gateway/history são preview-only (nunca
  copiados). O `HermesCreator` desta lane: links file compatível,
  description do SOUL.md quando `instructions` permitido, modelo do
  profile quando válido. Skills/routines/memories/MCP do profile
  NÃO importados (sem seam de escrita nesta interface) — documentado.
- Publish/Install/Update (fork): `AgentTemplateService.publish/install`
  e `AgentMarketplaceService.install` dependem de CentralAuth remoto
  (`requestAuthorized`/`downloadAuthorized` `/v1/agent-templates/`,
  `/v1/marketplace/agents/`). No Go não existe cliente marketplace
  (`internal/skills/marketplace.go`: "no marketplace catalog on this
  host"; `internal/account` não exporta requestAuthorized genérico).
  ⇒ Publisher/Installer/Updater ficam GATED honestos: adapters
  validados atrás de funcs remotas injetáveis; sem func, o wiring
  NÃO injeta (capability segue unannounced, rota 400 honesto) e o
  `Gate` do extras segue fechado. Nada de shareUrl local fabricado.

## Desenho

- `go/internal/teamapi/agent_marketplace_producers.go`:
  `AgentMarketplaceCreator` (extras.AgentCreator),
  `AgentMarketplaceHermesCreator` (extras.HermesCreator),
  `AgentMarketplacePublisher`/`AgentMarketplaceInstaller`/
  `AgentMarketplaceUpdaterAdapter` (gated, func injetável),
  `AgentMarketplaceWiring` + `NewAgentMarketplaceWiring` + `Attach`
  (injeta nos campos nil do svc, abre o Gate só com installer real,
  re-chama `WithAgentTailCapabilities` para decidir os anúncios).
- Testes herméticos em `agent_marketplace_test.go` (TempDir, SQLite
  fixture `sqlStoreFixture`, ChannelStore real sobre o mesmo DB).

## Entrega (2026-12-09)

Arquivos criados:

- `go/internal/teamapi/agent_marketplace_producers.go` (1006 linhas):
  `AgentMarketplaceCreator` (extras.AgentCreator real: profile via
  `AgentCreateStore.InsertCreatedAgent` + workspace 0700 + mapa
  key→agentId; canais via `ChannelStore.Save` com membros/lead
  resolvidos; rollback = workspace removido no insert falho, como o
  `deleteAgent` do Bun), `AgentMarketplaceHermesCreator`
  (extras.HermesCreator real: links file Bun-compatível
  `openbot-hermes-imports-v1.json` v1, SOUL.md→description via
  `personaInstructions` (2000 UTF16 + pointer), SOUL longo copiado
  p/ `imported/hermes/SOUL.md` no workspace, modelo do profile
  validado, re-import retorna o agente linkado sem duplicar),
  adapters gated `AgentMarketplacePublisher`/`AgentMarketplaceInstaller`/
  `AgentMarketplaceUpdaterAdapter` (validação de shape: bounds do
  codec, card base64 PNG, `extras.ValidTimezone`, resposta remota
  validada; sem func = unsupported honesto; erros remotos → 409
  como as rotas Bun), `AgentMarketplaceWiring` + `Attach` (injeta
  só produtores reais nos campos nil do svc, abre o Gate só com
  installer completo, re-decide via `WithAgentTailCapabilities`).
- `go/internal/teamapi/agent_marketplace_test.go` (560 linhas):
  8 testes herméticos (creator+canal diretos, rollback de
  workspace, wiring anuncia import-v1/v2+hermes e serve
  stage→apply ponta-a-ponta, hermes ponta-a-ponta com links e
  anti-duplicação, personaInstructions+SOUL longo, adapters gated,
  remote funcs anunciam/serve publish+install+update, sem store
  tudo gated).

Implementado vs bloqueado:

- ✅ `agent-import-v1`/`agent-import-v2`: Creator real + anúncio
  (gate existente em agent_tail/announce_audit lê o campo vivo).
  Divergência: files/skills/routines/memories do zip e instructions
  do canal NÃO restaurados (staged store guarda só o preview);
  título não persistido pelo summary atual do agent_create.
  Ativação do restante: extras reter o arquivo no stage.
- ✅ `hermes-import-v1`: HermesCreator real + anúncio. Divergência:
  skills/routines/memories/MCP do profile não importados (sem seam
  de escrita); re-import linkado não atualiza description (sem
  update verb no AgentCreateStore). Secrets/terminal/gateway/
  history nunca copiados (preservado do Bun; teste cobre .env dummy).
- 🔒 `agent-publish-v1`/`agent-install-v1`/`agent-update-v1`:
  GATED honestos (não anunciadas): dependem do marketplace remoto
  CentralAuth (`requestAuthorized` `/v1/agent-templates/` +
  `/v1/marketplace/agents/` no Bun), inexistente no host Go
  (`internal/skills`: "no marketplace catalog on this host").
  Adapters prontos atrás de `RemotePublish/RemoteInstall*/RemoteUpdateMarketplace`;
  com funcs reais ligam e anunciam pelos gates existentes. Sem
  shareUrl local fabricado.

## Linhas do coordenador

Âncora: `go/internal/daemon/admin.go`, logo após o bloco do
announce audit (linhas 297–304 hoje) e antes de
`attachedMiscAdmin` (linha 305):

antes:
```go
	attachedAudit := d.router.WithAnnounceAuditCapabilities(teamapi.AnnounceAuditDeps{
		Store:                   d.sqlStore,
		Extras:                  svc,
		HostIdentity:            hostIdentity,
		HostAppearance:          hostAppearance,
		OnHostAppearanceChanged: d.emitHostAppearance,
	})
	d.logf("daemon: announce audit attached: %v", attachedAudit)
```

depois (acrescentar logo após):
```go
	attachedMarketplace := teamapi.NewAgentMarketplaceWiring(teamapi.AgentMarketplaceDeps{
		Store:           d.sqlStore,
		TailStore:       d.sqlStore,
		Channels:        d.channelStore,
		AgentsRoot:      filepath.Join(d.userData, "agents"),
		HermesLinksPath: filepath.Join(d.userData, "openbot-hermes-imports-v1.json"),
		ImportSpoolDir:  filepath.Join(d.userData, "agent-import-v2-spool"),
	}).Attach(d.router, svc)
	d.logf("daemon: agent marketplace attached: %v", attachedMarketplace)
```

Efeito esperado na fiação: log `agent marketplace attached:
[agent-import-v1 agent-import-v2 hermes-import-v1]` (publish/
install/update seguem fora até existirem funcs remotas); nenhuma
capability anunciada a mais. Ordem: depois de AddAdminRoutes;
depois do agent_tail/audit tanto faz (eles leem os campos vivos e
o Attach re-decide), mas o bloco acima mantém um único ponto
legível. `d.channelStore` é `*teamapi.ChannelStore` e satisfaz
`AgentMarketplaceChannelStore` (Save/Delete — provado nos testes).

## Testes executados (PC, 2026-12-09)

```
gofmt -w agent_marketplace_producers.go agent_marketplace_test.go   # ok
GOMAXPROCS=4 go build ./internal/extras ./internal/teamapi          # ok
GOMAXPROCS=4 go vet ./internal/extras ./internal/teamapi            # VET_OK
GOMAXPROCS=4 go test ./internal/teamapi -run 'TestAgentMarketplace' -count=1 -v
# PASS 8/8 (0.022s): CreatorCreatesAgentAndChannel,
# CreatorRollsBackWorkspaceOnInsertFailure,
# WiringAnnouncesImportAndHermesOnly, HermesImportEndToEnd,
# HermesPersonaInstructions, GatedAdaptersValidateAndDelegate,
# WiringWithRemoteFuncsAnnouncesAndServes,
# WiringWithoutStoreStaysGated
GOMAXPROCS=4 go test ./internal/extras -count=1                     # ok
GOMAXPROCS=4 go test ./internal/teamapi -run 'TestAgentTail|TestAnnounceAudit|TestAgentExt|TestAgentCreate' -count=1  # ok, sem regressão
```

## Rascunho para docs/go-migration-prompt.md (Progresso)

> Lane `agent_marketplace` (2026-12-09): producers concretos em
> `go/internal/teamapi/agent_marketplace_producers.go` —
> `AgentMarketplaceCreator` (extras.AgentCreator sobre
> AgentCreateStore + ChannelStore, rollback de workspace) e
> `AgentMarketplaceHermesCreator` (links file
> `openbot-hermes-imports-v1.json`, SOUL.md→description, sem
> duplicar em re-import). `AgentMarketplaceWiring.Attach` injeta
> nos campos nil do svc e re-decide anúncios via o gate do
> agent_tail: **agent-import-v1, agent-import-v2 e
> hermes-import-v1 passam a anunciar** com a fiação de 1 bloco no
> `daemon/admin.go`. Publisher/Installer/Updater ficam gated
> honestos (adapters validados atrás de funcs remotas
> injetáveis): o marketplace CentralAuth não tem cliente no host
> Go, então agent-publish-v1/agent-install-v1/agent-update-v1
> seguem unannounced com 400 honesto. Divergências documentadas:
> payload do zip de import (files/skills/routines/memories) não
> restaurado (staged store só guarda o preview) e skills/
> routines/memories/MCP do Hermes não importados. Testes focados
> 8/8 verdes no PC.

## Riscos / divergências honestas

- Import: agente importado nasce sem skills/files/rotinas/
  memórias do arquivo — anunciar import-v1/v2 com isso é a
  decisão desta lane (a interface `extras.AgentCreator` foi
  desenhada sobre o preview); se o orquestrador preferir paridade
  total antes do anúncio, basta não ligar o bloco do coordenador
  até o staged store reter o arquivo (os produtores já existem).
- Título do agente importado é validado (≤120) mas não persistido:
  `InsertCreatedAgent` grava `title:""` (lane agent_create).
- Hermes: re-import linkado retorna o agente sem atualizar a
  description (Bun usa updateAgent); o SOUL só é lido quando o
  item `instructions` está na seleção. Links key = `filepath.Clean`
  do Path do preview (extras), não realpath como o Bun.
- Creator map key→agentId vive no processo (mesma semântica do
  mapa por-apply do Bun, com overwrite por creates posteriores).
- Publish/install/update: nada anunciado sem func remota; se o
  coordenador injetar funcs só de teste/stub em produção, os
  adapters validarão shape mas a capability anunciará sobre um
  produtor que não é o marketplace real — a fiação acima não o faz.
