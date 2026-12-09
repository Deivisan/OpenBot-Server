---
lane: discord_access
status: done
model: Muse Ember 1.1 Free (muse-ember-1.1-free)
session: ses_da41ce66affciaxgh5eV4UWM0o
host: pc
updated: 2026-12-09T14:44:55-03:00
---

# discord_access — discord-access-v1

Objetivo: 3 rotas `/v1/admin/connectors/discord/{access,roles,access/update}` em arquivos novos `go/internal/connectors/discord_access_*.go`, sem editar existentes. Driver injetável + store em diretório injetável. Não anunciar capability sem produtor real (coordenador decide fiação).

## Marco 2026-12-09T14:39 — início
- Ambiente: nproc=16, brief declara PC (path `/home/deivi/Projetos/OpenBot-Server-worktrees/go`, branch `go`). Nota: `/sys/class/thermal` existe neste PC, check phone falso-positivo; sigo brief PC com `GOMAXPROCS=4` focado.
- Skills carregadas: golang-how-to, golang-security, golang-testing.
- Próximo: ler inventário §L6, contrato TS, Bun, Go existente.

## Marco 2026-12-09 — leitura concluída, desenho fechado
- Contrato (`discord-access-v1.ts` @5221b9a): access `{workspaceId}→{allowedRoles[]≤50}`, roles `{workspaceId}→{roles[]≤250}`, update `{workspaceId,allowedRoles}→{allowedRoles}`; role `{id:identifier,name≤100}`. L6/inventário: MISSING, announced no Bun.
- Bun (`route-discord-access.ts`, `messaging-service.ts:881-925`, `messaging-store.ts:154-183`): requireAdmin; `requireConnection("discord")` (sem registro → "This Discord server is not connected."); access/update leem/gravam `projection_messaging_allowed_roles` (ordenação created_at,name,id; upsert preserva created_at); roles exige adapter live (`discordRelayUnavailable`), erro `invalid_request`→`discordRolesUnsupported`, nomes truncados a 100 UTF-16 (`roleName`). `parseDiscordAllowedRoles`: id `/^[0-9]{1,24}$/`, nome ≤100, sem ids duplicados.
- Go hoje: `DiscordDriver` sem `Roles()` (op `listRoles` existe no relay contratado); ingress NÃO enforca allowedRoles (só Bun `#authorAllowed`); overview via `Registry.Overview`.
- Desenho: `discord_access.go` (serviço+handlers+`WithDiscordAccess`+`DiscordDriver.ListRoles` via `d.call`), `discord_access_store.go` (JSON atômico 0600 em dir injetável, mesma ordenação), handlers `Admin:true`, erros honestos 400 (nunca 500 p/ sem conexão/driver). Sem anúncio nesta lane (coordenador).

## Marco 2026-12-09T14:44 — implementação + testes concluídos
- Arquivos novos (só prefixo `discord_access_`): `discord_access.go`, `discord_access_store.go`, `discord_access_test.go`.
- Build/vet/test focados verdes (ver §Testes). Observação de ambiente: durante a lane, `go build ./internal/connectors` falhou temporariamente por arquivos de outras lanes em paralelo (`internal/vault/pm_store.go`, `internal/turns/uiblock_a_facets.go`) — fora do escopo, resolvido por elas; nenhum arquivo alheio foi tocado.

## Relatório final

### 1. Arquivos criados
- `go/internal/connectors/discord_access.go` — serviço `DiscordAccessService` (driver injetável `DiscordAccessDriver`, connected injetável), 3 handlers admin, `WithDiscordAccess(svc) []teamapi.Route`, adapter `NewDiscordAccessServiceForRegistry`, e `(*DiscordDriver).ListRoles` (op `listRoles` via `d.call`, decode fiel a `decodeDiscordRoles`).
- `go/internal/connectors/discord_access_store.go` — store JSON atômico (temp+rename, 0600, mutex) em diretório injetável; ordenação/retenção de `created_at` fiéis ao Bun; arquivo corrompido = erro, nunca wipe silencioso; dir vazio = memória.
- `go/internal/connectors/discord_access_test.go` — testes herméticos (fake driver da lane + `fakeDiscordCall` existente), `t.TempDir()`, zero rede/segredos.
- `docs/lanes/discord_access.md` — este relatório.

### 2. Implementado vs. adiado/bloqueado
Implementado (tudo com evidência no fork @5221b9a):
- Rotas POST `access`/`roles`/`access/update` com shapes exatos do codec (`{allowedRoles}`/`{roles}`, listas nunca null), `Admin:true` (Bun `requireAdmin`), capacidade `discord-access-v1` rotulada mas **não anunciada** por esta lane.
- Validação: workspaceId identificador (≤128 UTF-16, não-branco); roles ≤50 (update) / ≤250 (roles), id `^[0-9]{1,24}$`, nome ≤100 UTF-16, sem ids duplicados no update → 400 `invalid_request` "allowedRoles is invalid."
- Sem guild conectada (check injetado; em produção = `Registry.Overview(PlatformDiscord)`, espelho de `#requireConnection`): 400 honesto "This Discord server is not connected." — nunca 500.
- Roles sem driver/relay: 400 `discordRelayUnavailable`; recusa `invalid_request` do Discord: 400 `discordRolesUnsupported` (textos i18n en verbatim); nomes clipados a 100 UTF-16 sem partir par surrogate (Bun `roleName`).
- Store persistente por guild com a semântica do Bun (`replaceAllowedRoles`: upsert retém `created_at`, ordena created_at→nome→id, lista vazia = todos).
- `AuthorAllowed(workspaceId, authorRoleIDs)` exportado (espelho de `#authorAllowed`) como seam p/ o transport.
Adiado/bloqueado (honesto):
- **Enforcement no ingress NÃO fiado**: `discord_transport.go` hoje não consulta a allow-list (só o Bun enforca). `access/update` persiste overrides que ainda não filtram mensagens — fiação do transport é do coordenador (ver §3 item 4). Não anunciei enforcement.
- Anúncio da capability: não feito (ver §3 item 3 — lote único do coordenador).

### 3. Linhas do coordenador (arquivos compartilhados, NÃO tocados)
1. `go/internal/connectors/routes.go:15-20` — campo no `Service`:
   antes:
   ```go
   type Service struct {
   	GitHub    *GitHubService
   	Messaging *Registry
   	WhatsApp  *WhatsAppEngineAdapter
   	Channels  *ChannelRouter
   }
   ```
   depois: acrescentar `DiscordAccess *DiscordAccessService` (após `Channels`).
2. `go/internal/connectors/routes.go:61` — antes:
   ```go
   	}, whatsappCapsExtraRoutes(svc.WhatsApp)...)
   ```
   depois:
   ```go
   	}, whatsappCapsExtraRoutes(svc.WhatsApp)..., WithDiscordAccess(svc.DiscordAccess)...)
   ```
   (rotas com svc nil respondem 400 honesto; nada quebra se o item 3 atrasar, desde que não anunciadas.)
3. Anúncio (lote único com 1+2, senão o guard de capability reprova ou anuncia sem produtor):
   - Novo arquivo do coordenador `go/internal/teamapi/discord_access_caps.go` (padrão de `whatsapp_caps.go`): `func (r *Router) WithDiscordAccessCapability(announced bool)` — `ensureCapabilityDefLocked("discord-access-v1", refs das 3 rotas)` sempre; `setAnnouncedLocked(...)` só se `announced`.
   - `go/internal/daemon/daemon.go:301` — antes:
     ```go
     		d.router.WithConnectors(connectors.Routes(svc))
     ```
     depois (antes da linha):
     ```go
     		if da, err := connectors.NewDiscordAccessServiceForRegistry(svc.Messaging, userData); err != nil {
     			d.logf("daemon: discord access unavailable: %v", err)
     		} else {
     			svc.DiscordAccess = da
     		}
     		d.router.WithConnectors(connectors.Routes(svc))
     		d.router.WithDiscordAccessCapability(svc.DiscordAccess != nil)
     ```
     (erro de store = log + capability não anunciada, padrão não-fatal de `GitHub.Load` em daemon.go:290.)
4. (Follow-up separado) Enforcement: `Registry` ganhar campo com o `*DiscordAccessService` e `receiveDiscordMessage` (discord_transport.go) descartar autor fora de `AuthorAllowed(conn.WorkspaceID, msg.authorRoleIDs)` quando a lista for não-vazia — paridade com Bun `#authorAllowed` (messaging-service.ts:1718-1723). Fora do escopo desta lane (arquivo existente).

### 4. Testes escritos e executados (PC, focados)
```sh
cd go
GOMAXPROCS=4 go build ./internal/connectors                      # ok (sem saída)
GOMAXPROCS=4 go vet ./internal/connectors                        # ok (sem saída)
GOMAXPROCS=4 go test ./internal/connectors -run 'TestDiscordAccess|TestDiscordDriverListRolesViaRelayCall' -count=1
# ok  github.com/Deivisan/OpenBot-Server/go/internal/connectors 0.012s
GOMAXPROCS=4 go test ./internal/connectors -run 'TestDiscordAccess|TestDiscordDriverListRolesViaRelayCall' -count=1 -race
# ok  ... 1.063s
```
Cobertura: rotas/capability/admin + svc nil honesto; fluxo access→update→roles + persistência entre serviços (arquivo 0600) + `AuthorAllowed`; ordenação/retenção de `created_at` (2 cenários); validação (13 subtests: workspace ausente/branco/longo, allowedRoles ausente/não-array/null, id não-numérico/25 dígitos, nome ausente/>100 UTF-16 com astral, duplicados, corpo não-objeto, 51 roles; fronteira 50 roles/100 unidades aceita); guild desconhecida nas 3 rotas (400 not-connected, nunca 500); failures do driver (invalid_request→texto próprio, demais→relay-unavailable, nil driver, >250, id inválido, clip de nome 99a+emoji e 60 emojis); `DiscordDriver.ListRoles` via `fakeDiscordCall` (op/guild gravados, guild alheia=zero chamadas, decode inválido, sem call path); adapter Registry (roles via relay fake, `DiscordReady=false` degrada roles mas não access); store corrompido = erro de construção.
Nota: 1 falha inicial foi da **expectativa do meu teste** (ordenação no mesmo batch), não do código — o Bun ordena por nome quando `created_at` empata; teste corrigido e prova de retenção refeita em batches distintos.

### 5. Rascunho p/ `docs/go-migration-prompt.md` (Progresso)
> discord-access-v1: 3 rotas admin (access/roles/access/update) implementadas em `connectors/discord_access*.go` com driver Discord injetável (`listRoles` via relay), store arquivo 0600 por guild (semântica `replaceAllowedRoles` do Bun) e erros honestos 400 (not-connected/relay-unavailable). Fiação+anúncio aguardam lote do coordenador (routes.go/daemon.go/teamapi); enforcement no ingress Discord segue follow-up registrado.

### 6. Riscos/divergências honestas
- Enforcement ingress ausente (acima): quem só fiar rotas+anúncio terá a tela funcionando e persistindo, mas mensagens de roles não-permitidas ainda passam — anunciar antes do follow-up 4 é paridade pela metade; recomendo anunciar junto ou aceitar explicitamente.
- Store em JSON próprio (não a tabela SQLite `projection_messaging_allowed_roles` do Bun): hosts que migrarem userData entre Bun→Go não herdam allow-lists já gravadas pelo Bun. Migração de dados, se desejada, é trabalho do coordenador.
- `roles` exige `DiscordReady` (adapter registry): sem relay live responde relay-unavailable como o Bun; guild conectada sem sessão relay nunca lista roles (correto por paridade).
- Mensagens de erro de validação seguem o texto do Bun onde ele existe ("allowedRoles is invalid."); divergências de redação pré-existentes do pacote (ex. `stringField`) foram mantidas por consistência.
- Ambiente: `test -d /sys/class/thermal` deu falso-positivo neste PC (nproc=16, worktree de PC); segui o brief (host PC declarado) com comandos focados.
