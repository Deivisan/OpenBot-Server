---
lane: manifest_startup
status: done
model: muse-ember-1.1-free
session: ses_da3f6454affedc19ReBDztBv2s
host: pc
updated: 2026-12-09T15:33:19-03:00
---

# manifest_startup — validação de manifesto no startup

## Início (2026-12-09T15:22-03:00)

- Host: PC (`/home/deivi/Projetos/OpenBot-Server-worktrees/go`, branch `go`,
  nproc 16, Ryzen 7 5700G — o `test -d /sys/class/thermal` dá falso positivo
  neste kernel desktop; brief manda compilar/testar focado).
- Furo (manifest_audit.md §Furos #1, linhas 60-69 e 218-220): `Router.Validate()`
  (`go/internal/teamapi/teamapi.go:365-380`) só roda em teste; nenhum caller
  produtivo. Quem garante announced⇒handler em runtime é o filtro silencioso
  de `Capabilities()` (`teamapi.go:386-407`): def anunciada sem handler some
  do dump sem alarme.
- Objetivo desta lane: arquivos NOVOS com prefixo `manifest_startup_` em
  `go/internal/teamapi/` —
  `manifest_startup_validate.go` (wrapper `StartupValidation(router)` +
  `(*Router).ValidateAnnounced()`, read-only, erro detalhado juntando
  TODOS os problemas: announced-sem-handler, rota duplicada
  (Method+Pattern exato na tabela), ref desconhecida em def anunciada;
  defs gated/não-anunciadas ignoradas, markers zero-rota vacuosamente ok,
  nil-router seguro) e `manifest_startup_test.go` (routers sintéticos).
- Sem editar `teamapi.go`/`daemon*.go`, sem mudar anúncio. Fiação = linha
  do coordenador no fim de `daemon.New` (detalhe no relatório final).
- Skills carregadas: `golang-how-to`, `golang-testing`, `golang-safety`.

## Marco: `manifest_startup_validate.go` criado

- `StartupValidation(router *Router) error` + `(*Router).ValidateAnnounced() error`
  (método nil-safe), read-only, sob `r.mu.RLock` + `lookupLocked` (mesma
  semântica de `Validate`/`Capabilities`).
- Coleta TODOS os problemas (`errors.Join`, 1 linha cada): announced sem
  handler (mesmo wording de `Validate`), ref desconhecida em def anunciada,
  rota duplicada (Method+Pattern exato, reportada na 2ª ocorrência).
- Ignora defs não-anunciadas/gated (refs desconhecidas/sem handler são o
  estado honesto delas) e markers anunciados zero-rota (vacuoso). Não
  sinaliza overlap literal×`{param}` (intenção de `lookupLocked`).

## Marco: testes + verificação no PC

- `manifest_startup_test.go`: routers sintéticos `&Router{routes, defs}`
  (mesmo padrão de `teamapi_test.go:217`), zero rede/store/userData.
  Casos: announced-ok (handler, marker zero-rota, ref concreta servida
  por padrão `{param}`), sem-handler, ref desconhecida, rota duplicada
  (outro método não conta), gated não-anunciada (sozinha e ao lado de
  anunciada ok), todos-os-problemas (`errors.Join`), nil-router
  (função e método em receiver nil), router real do core
  (`NewRouter(newFakeStore())`).

## Arquivos criados

1. `go/internal/teamapi/manifest_startup_validate.go` — `StartupValidation(router)`
   + `(*Router).ValidateAnnounced()`: gate read-only do startup.
2. `go/internal/teamapi/manifest_startup_test.go` — 8 testes herméticos acima.
3. `docs/lanes/manifest_startup.md` — este relatório.
   Nenhum arquivo existente editado; nenhuma capability anunciada/alterada.

## Implementado vs. bloqueado/adiado

- Implementado: wrapper detalhado (todos os problemas de uma vez, não só
  o primeiro como `Validate`), nil-safe, sem tocar `Announced`/rotas —
  `Capabilities()` mantém o filtro atual (sem-handler continua fora do
  dump; agora o boot também sabe dizer por quê).
- Bloqueado por desenho (arquivo compartilhado): a fiação em
  `daemon.New` — linha do coordenador abaixo. Sem ela, o gate só roda
  onde for chamado (hoje: testes desta lane).
- Adiado/evidence gap: validar o router **totalmente attached** (via
  `daemon.New`) — build/test do daemon completo é do orquestrador;
  aqui cobertos sintéticos + core `NewRouter`.

## Linha do coordenador (exata)

Arquivo `go/internal/daemon/daemon.go`, fim de `New()`, após o último
attach (`AttachAdmin`, linhas 1048–1050 no snapshot das 15:33 — a árvore
está em movimento, conferir a âncora pelo snippet). `fmt` e `teamapi`
já estão importados; inserção única, logo antes do `return d, nil`:

```go
	// Admin dispatcher (skills/vault/extras): exactly once — a second
	// call would duplicate the routes.
	if err := d.AttachAdmin(); err != nil {
		d.logf("daemon: admin unavailable: %v", err)
	}

	if err := teamapi.StartupValidation(d.router); err != nil {
		return nil, fmt.Errorf("daemon: %w", err)
	}

	return d, nil
```

Alternativa soft (se o orquestrador preferir não travar o boot no
primeiro rollout — ver Riscos): trocar o `return` por
`d.logf("daemon: startup manifest invalid: %v", err)`.

## Testes executados (PC, `go/`, resultados reais)

- `gofmt -w` nos 2 arquivos novos → limpo (`gofmt -l` vazio).
- `GOMAXPROCS=4 go build ./internal/teamapi` → BUILD_OK.
- `GOMAXPROCS=4 go vet ./internal/teamapi` → VET_OK.
- `go test ./internal/teamapi -run 'TestManifestStartup' -count=1 -v`
  → PASS (8 testes + subtests, 0.006s).
- Subconjunto do guard: `-run 'TestManifestStartup|TestValidatePassesOnRealRouter|TestGuardFailsWhenAnnouncedCapabilityLacksHandler|TestCompatibilityAnnouncesServedCapabilities' -count=1 -timeout 180s`
  → PASS (0.021s).
- Suíte COMPLETA da package (`go test ./internal/teamapi -count=1`):
  FAIL por timeout de 600.101s — o dump de goroutines (cauda) mostra
  testes de outras lanes parados em `t.Parallel()` (feedback_wire,
  baseline_extras) e a goroutine culpada ficou fora do `tail -n 30`;
  sob contenção de lanes + árvore em movimento, não atribuível a esta
  lane (o wrapper novo não é chamado por código produtivo e os testes
  da lane passam isolados em ms). Orquestrador: re-rodar no gate limpo.

## Rascunho para `docs/go-migration-prompt.md` (Progresso)

- manifest_startup: `teamapi.StartupValidation`/`ValidateAnnounced`
  (gate read-only: announced-sem-handler, ref desconhecida e rota
  duplicada com erro detalhado; gated intactas) + 8 testes herméticos;
  falta a linha do coordenador no fim de `daemon.New` após `AttachAdmin`.

## Riscos / divergências honestas

- Fiação fatal pode travar o boot se o router totalmente attached tiver
  duplicata latente (auditoria: `turn_retry` append incondicional,
  attaches duplos tail/audit). Recomendado: validar primeiro com a
  variante log-only ou com o dump do gate, e só então o `return`.
- Duplicata é Method+Pattern **exato**: overlaps `{id}`×`{agentId}` não
  são sinalizados (paridade com `lookupLocked`); rota morta por overlap
  de params continua invisível ao gate.
- Suíte completa da package não fechou verde nesta lane (timeout 600s,
  §Testes) — evidência desta lane é build+vet+filtrados.
- Host detectado como PC pelo brief/caminho/nproc (16); o teste
  `/sys/class/thermal` dá positivo neste desktop — não segui essa
  heurística cega.
