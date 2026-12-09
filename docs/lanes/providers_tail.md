---
lane: providers_tail
status: done
model: Muse Ember 1.1 Free (opencode-go/muse-ember-1.1-free)
host: pc
session: unknown
updated: 2026-12-09T18:02:38Z
---

# providers_tail — auditoria inicial

## Ambiente
- PC per brief: nproc=16, worktree `/home/deivi/Projetos/OpenBot-Server-worktrees/go`, branch `go`.
- Nota: `test -d /sys/class/thermal` retorna phone neste host (thermal presente no PC);
  brief do usuário declara Host PC explicitamente — prevalece PC (testar focado).
- Fork pin: `/home/deivi/Projetos/openbot-0850` @ `5221b9a`.

## Leitura feita
- `AGENTS.md`: decisão lock opencode-only (§12 inventário: só provider `opencode`,
  sem provider accounts no app; gate honesto primeiro, não 30 produtores reais).
- Inventário §6 providers (linhas 324-357): 6 MISSING = antigravity-code-sign-in-v1,
  claude-api-key-v1, codex-api-key-v1, mistral-code-sign-in-v1,
  provider-account-pool-models-v1, provider-accounts-events-v1 — todos
  "no own HTTP routes", Bun headless gated-off. §8: provider-many-accounts-v2 MISSING,
  Bun announced (fallthrough), sem rotas próprias.
- Go existente `providers_gated.go`: já declara consts das 6 + manifest-only unannounced
  (WithProvidersGated linhas 331-350) e anuncia provider-model-source-v1 +
  provider-many-accounts-v1. NÃO editar esse arquivo.
- Skills: golang-how-to, golang-testing, golang-safety carregadas.

## Hipótese a auditar (contratos + Bun)
- As 6 são side-projection/event/marker sem rota HTTP própria; sob lock opencode-only
  não há produtor real (admin.providers / providerAccounts ausentes no headless).
  Esperado: declarar defs, NÃO anunciar nenhuma; v2 só anunciar se contrato/Bun
  provarem produtor equivalente (v1 já anunciado; v2 sem base servida = não anunciar).

## Auditoria (fork @5221b9a + Bun src/main/team-api-server.ts)

| Capability | Contrato | Rota própria | Gate Bun headless | Produtor sob lock opencode |
|---|---|---|---|---|
| antigravity-code-sign-in-v1 | marker 1 linha | não | `admin.providers !== undefined` (switch :3764-3767) — headless não passa | nenhum (rides code-login gated) |
| claude-api-key-v1 | marker + CLAUDE_API_KEY_ACCOUNT_ID | não | idem | nenhum (rides api-key gated) |
| codex-api-key-v1 | marker 1 linha | não | idem | nenhum |
| mistral-code-sign-in-v1 | marker 1 linha | não | idem | nenhum |
| provider-account-pool-models-v1 | marker 1 linha | não | `providerAccounts !== undefined` (:3668) | nenhum (pool gated) |
| provider-accounts-events-v1 | evento provider-accounts-changed + parts/merge | não (evento) | `providerAccounts !== undefined` (:3662) | nenhum emissor |
| provider-many-accounts-v2 | codec limite peer 100 (v1=20, frozen=10) | não | sem case → fallthrough `return true` (:3891) → Bun ANUNCIA | nenhum em qualquer limite (list gated 400) |

- Headless main.ts:1088 não passa `admin.providers` nem `providerAccounts` (grep vazio).
- Go: `WithProvidersGated` (daemon.go:703) já declara as 6 unannounced e anuncia
  v1 many-accounts (precedente fallthrough, não reabrir aqui). v2 não existe no Go.
- Decisão: attach declara as 7 defs (6 idempotentes + v2 nova), anuncia NENHUMA;
  espelha lógica pura peer-limit e reload/evento p/ a lane produtora futura.

## Implementação

- `go/internal/teamapi/providers_tail_caps.go` — const v2 (única nova; as 6 v1 já
  existem em providers_gated.go, não redeclaro), limites 10/20/100 + peer-limit puro,
  espelhos puros providerAccountsReload/isReload/event (parts accounts/models/pools/
  poolStrategies/liveVoice, teto 32, nome ≤64 UTF-16, desconhecido→"all"),
  `WithProvidersTailCapabilities()` idempotente: garante 7 defs, anuncia NENHUMA,
  zero rotas.
- `go/internal/teamapi/providers_tail_caps_test.go` — hermético (fake store, sem rede).

## Testes executados (PC, focado)

```sh
gofmt -w internal/teamapi/providers_tail_caps.go internal/teamapi/providers_tail_caps_test.go
GOMAXPROCS=4 go build ./internal/teamapi   # OK
GOMAXPROCS=4 go vet ./internal/teamapi     # OK
GOMAXPROCS=4 go test ./internal/teamapi -run 'TestProvidersTail' -count=1 -v  # PASS (todas)
GOMAXPROCS=4 go test ./internal/teamapi -run 'TestProvidersGated|TestProviderModelSources|TestProvidersTail' -count=1  # ok 0.015s
```

Nota: uma rodada intermediária falhou compile por `browser_tail_store.go:180`
(lane irmã em escrita paralela no mesmo pacote); confirmada transitória — rerun verde.

## Linhas do coordenador (daemon)

Arquivo `go/internal/daemon/daemon.go`, âncora exata (1 linha):
`d.router.WithProvidersGated(teamapi.ProvidersGatedDeps{})`
Inserir logo DEPOIS dela:

```go
	d.router.WithProvidersTailCapabilities()
```

(Opcional, padrão das vizinhas: `d.logf("daemon: providers tail attached: %v", ...)`.
Sem isto, as 7 defs só existem se a lane for chamada; efeito hoje = só manifest.)

## Anunciadas vs não

- **Nenhuma anunciada** (6 MISSING + v2): sem produtor sob o lock opencode-only
  (sem admin.providers/providerAccounts/emissor). Ativação = produtor real de
  contas derrubar os gates 400 juntos.
- Divergência registrada: Bun anuncia v1+v2 many-accounts por fallthrough; o Go já
  anuncia v1 (providers_gated, precedente deles); v2 fica def-only por decisão
  desta lane — flip de 1 linha se o coordenador quiser paridade estrita com v1.

## Marcos
- [x] início + leitura inventário/AGENTS/gated
- [x] auditoria contratos fork + Bun team-api
- [x] implementação providers_tail_*.go
- [x] testes herméticos + focado PC
- [x] relatório final PT-BR
