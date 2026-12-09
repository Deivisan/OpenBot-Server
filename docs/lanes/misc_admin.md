---
lane: misc_admin
status: done
model: Muse Ember 1.1 Free
session: unknown
host: pc
updated: 2026-12-09T15:05:00-03:00
---

# Lane misc_admin — cluster admin/settings MISSING

Objetivo: `model-visibility-v1`, `model-visibility-kept-v1`, `model-steering-v1`,
`prompt-cache-ttl-v1` (+`-pi-v1`), `context-compaction-sizes-v1`,
`cache-expiry-compaction-v1`, `custom-agents-v1`, `near-wallet-v1` (se viável).
Arquivos novos apenas em `go/internal/teamapi/` com prefixo `misc_admin_`.

## Marcos
- [x] Início: nproc=16, deivihome x86_64 → PC (brief); `/sys/class/thermal` existe neste desktop (heurística phone não se aplica). Skills: golang-how-to, golang-testing, golang-safety.
- [x] Leitura: inventário §misc/§admin; contratos pinados @5221b9a (8 módulos); Bun routes+stores (`src/main/team-api/route-*.ts`, `*-preference-store.ts`, `model-visibility.ts`, application-services.ts:622-631); Go `settings.go`/`providers_gated.go`/`agent_settings_routes.go`/`host_admin*.go`/`daemon/admin.go`.
- [x] `misc_admin_store.go` — stores file-backed userData (nomes/forma Bun): PromptCacheTtl (`openbot-prompt-cache-ttl-v1.json`, default "5m"), CacheExpiryCompaction (`openbot-cache-expiry-compaction-v1.json`, default true), ContextCompactionSizes (`openbot-context-compaction-sizes-v1.json`, 8 providers, default 200000, claude fora do arquivo) + ClaudeCompactWindowStore interna (`openbot-claude-compact-window-v1.json`), ModelVisibility hidden (`openbot-model-visibility-v1.json` {version,providers:{p:{hidden}}}).
- [x] `misc_admin_routes.go` — handlers/decoders das 6 famílias servidas; seams Models/SteeringModels/InUse; picker hidden/in-use (kept/older/new).
- [x] `misc_admin_caps.go` — `WithMiscAdminCapabilities` (único attach); gated custom-agents (3 rotas) + near-wallet (16 rotas) reutilizando `gatedPostRoutes` de providers_gated.go.
- [x] `misc_admin_test.go` — 7 testes herméticos (t.TempDir + fakeStore).
- [x] gofmt/build/vet/test focados no PC (ver resultados abaixo).

## Implementado vs bloqueado

Implementado (rotas servidas, shape exato dos contratos):
- prompt-cache-ttl-v1: POST settings/update; ttl "5m"|"1h", inválido → 400 "Prompt cache time is required." (texto Bun). Admin.
- prompt-cache-ttl-pi-v1: sem rotas próprias (marker da mesma setting p/ pi; Bun gateia nas duas na mesma dep, team-api-server.ts:3790). Entrada de manifesto anunciada junto.
- cache-expiry-compaction-v1: POST settings/update {enabled} estrito (bool JSON; null/string → 400, precedente decodeBoolField). Admin.
- context-compaction-sizes-v1: POST settings/update {provider ∈ 8, tokens null|int 100000..1000000}; inválido → 400 texto Bun route. Claude persiste no arquivo próprio Bun. Admin.
- model-visibility-v1: settings/update (Admin) + listing (member); store hidden real; update shown=null limpa, shown=[...] recalcula hidden = (hidden fora da lista) ∪ (listados não mostrados) — Bun #set exato.
- model-visibility-kept-v1: kept (member) = hidden ∩ in-use via picker.
- model-steering-v1: list (member) = seam SteeringModels filtrado pelo picker (hidden não-em-uso cai).

Anunciadas (attach com Dir, ver `WithMiscAdminCapabilities`): prompt-cache-ttl-v1, prompt-cache-ttl-pi-v1, cache-expiry-compaction-v1, context-compaction-sizes-v1 sempre com Dir; model-visibility-v1 + model-visibility-kept-v1 só com seam Models; model-steering-v1 só com seam SteeringModels. Sem seam: handlers respondem 400 `modelVisibilityUnsupported` (texto Bun) e nada é anunciado — paridade com Bun headless gated + precedente agent-usage-limit switch. Motivo: o host Go não tem catálogo de modelos (seam de fast/speed em agent_settings2.go também é nil); anunciar sem produtor anunciaria picker quebrado.

Bloqueado/seam honesto (nunca anunciado):
- custom-agents-v1: 3 rotas gated 400 "This server cannot change its custom agents. Update OpenBot on it." (sem spawner; paridade Bun/Rust). Ativação: spawner real → trocar recusas por handlers, virar Admin, anunciar.
- near-wallet-v1: seam puro. 16 rotas gated 400 "This server cannot open its Vault from here. Update OpenBot on the host." (texto que o Bun headless usa, route-near-wallet.ts vaultUnsupported). Nem `status` signed-out é servido: sem wallet service, "signed-out" seria estado fabricado anunciando fluxo create que sempre falha. Ativação: wallet service NEAR real atrás das mesmas paths.

Divergência documentada (honesta): o picker NÃO porta o passo `defaultShownModelIds`/release-catalog do Bun (ModelReleaseCatalog sobre cache opencode models.json — 200 linhas TS). Sem produtor de catálogo no host Go, o seam `MiscAdminModel.Listing` ("new"/"older") é pré-computado pelo dono do catálogo; o picker aplica hidden/in-use/older por cima fielmente. Settings/update/listing/kept/steering shapes são exatos.

Nota de ambiente: o primeiro `go build ./internal/teamapi` falhou em `internal/mcp/uiblock_transport.go` (lane uiblock alheia, field/method `logf` duplicado — arquivo não meu, intocado). A lane vizinha corrigiu em seguida; build/vet/test finais rodaram no worktree real (abaixo).

## Linhas do coordenador (daemon/admin.go, AttachAdmin)

Âncora atual (linhas 287–293):
```go
	d.logf("daemon: agent access/defaults attached: %v", attachedAccessDefaults)
	if d.remoteGlue != nil {
```
Inserir entre elas:
```go
	// Misc admin settings (lane misc_admin): prompt-cache-ttl(+pi),
	// cache-expiry-compaction, context-compaction-sizes announced
	// with the userData stores; model-visibility/kept/steering stay
	// gated-400 + unannounced until the catalog lane wires the
	// Models/SteeringModels/InUse seams. custom-agents-v1 and
	// near-wallet-v1 are gated refusals (no spawner / no wallet).
	attachedMiscAdmin := d.router.WithMiscAdminCapabilities(teamapi.MiscAdminDeps{
		Dir: d.userData,
	})
	d.logf("daemon: misc admin attached: %v", attachedMiscAdmin)
```
Ativação futura dos seams (quando o catálogo de modelos existir): preencher `Models:` (linhas do catálogo → []MiscAdminModel com Listing pré-computado), `SteeringModels:` (linhas steersTurns) e `InUse:` (roster: provider/model de cada agente + backupModels/usageLimitReturn/pendingRuntime) nos mesmos deps — visibility/kept/steering passam a anunciar sem tocar rotas.

## Testes executados (PC, focados)

```
cd go && gofmt -w internal/teamapi/misc_admin_*.go   (limpo: gofmt -l vazio)
GOMAXPROCS=4 go build ./internal/teamapi            → BUILD OK
GOMAXPROCS=4 go vet ./internal/teamapi              → VET OK
GOMAXPROCS=4 go test ./internal/teamapi -run 'TestMiscAdmin' -count=1 -v
  TestMiscAdminPromptCacheTtl              PASS
  TestMiscAdminCacheExpiryCompaction       PASS
  TestMiscAdminContextCompactionSizes      PASS
  TestMiscAdminModelVisibility             PASS
  TestMiscAdminNilSeamsAreHonest           PASS
  TestMiscAdminGatedCustomAgentsAndNearWallet PASS
  TestMiscAdminEmptyDir                    PASS
ok  github.com/Deivisan/OpenBot-Server/go/internal/teamapi 0.007s
```
Cobertura: defaults Bun + persistência/forma dos arquivos + forma errada de arquivo (default), 400s de validação (ttl/enabled/tokens/provider/shown), sizes (8 providers, merge, claude em arquivo separado e fora do sizes, null), visibility (settings/update/listing/kept/steering com hidden+in-use, clear com null, arrays [] não-null, provider desconhecido válido), seams nil → 400 texto Bun sem anunciar, gated custom-agents/near-wallet (16 rotas) com texto exato + precedência sobre admin gate (membro remoto → 400 gated, settings admin → 403, kept member → 200), Dir vazio → gated 400 + settings 404, Validate() verde nos três cenários.

## Rascunho p/ docs/go-migration-prompt.md (Progresso)

> Lane misc_admin (2026-12-09): settings cluster MISSING fechado em `go/internal/teamapi/misc_admin_{caps,routes,store}.go` + testes. prompt-cache-ttl-v1 (+pi-v1, marker sem rotas), cache-expiry-compaction-v1 e context-compaction-sizes-v1 (8 providers, claude no arquivo Bun próprio) servidos de stores userData com nomes/forma Bun e anunciados via `WithMiscAdminCapabilities{Dir}`. model-visibility-v1/-kept e model-steering-v1: store hidden + picker hidden/in-use implementados; rotas anexadas mas gated-400 sem anunciar até o seam de catálogo (Models/SteeringModels/InUse) ser fiado — sem produtor de modelos no host Go hoje; o passo release-catalog `defaultShown` do Bun fica adiado no seam (Listing pré-computado). custom-agents-v1 = gated 400 honesto sem spawner (nunca anunciado); near-wallet-v1 = seam puro, 16 rotas gated 400 no texto Bun headless, nunca anunciado sem wallet real. Fiação: 1 bloco em daemon/admin.go AttachAdmin (ver docs/lanes/misc_admin.md). Testes: 7 PASS, build/vet limpos.

## Riscos/divergências honestas
- Picker sem release-catalog (acima): com seam real de catálogo, listings "new"/"older" dependem do Listing pré-computado pelo dono do catálogo; se ele não computar defaultShown, a aba "older" fica menos povoada que o Bun desktop — nunca errada no shape.
- Stores são stateless read-on-demand (precedente host_admin_preferences): updates concorrentes no mesmo arquivo = last-write-wins com rename atômico; Bun serializa por semáforo. Sem consumidor ao vivo dessas settings no host Go hoje, risco é teórico.
- cache-expiry update é estrito (bool JSON) enquanto a rota Bun coage `enabled===true`; o codec do cliente só envia bool, e as lanes Go vizinhas (decodeBoolField) são estritas — divergência só contra clientes fora do contrato.
- ClaudeCompactWindowStore exportado aqui compartilha o arquivo Bun com a futura lane claude-compact-window (rotas seguem gated em providers_gated.go); coordenador deve reutilizar este store/tipo quando ativar aquelas rotas para não duplicar o tipo.
