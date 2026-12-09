---
lane: account_caps_proof
status: done
model: Muse Ember 1.1 Free
session: unknown
host: pc
updated: 2026-12-09T00:00:00-03:00
---

# account_caps_proof

Objetivo: provar, com account/glue fake (não-nil), que o daemon anuncia
`context-usage-v1` e `conversation-delta-item-type-v1` (subcontados no dump sem
conta) e que `agent-publish/install/update` anunciam signed-in.

## Resultado (provado, com evidência executada)

Arquivo criado (único): `go/internal/daemon/account_caps_proof_test.go`
(package `daemon`, hermético: `t.TempDir()`, `httptest`, tokens fake óbvios).

| Cenário | `PublishSignedInGate` | context-usage-v1 | conversation-delta-item-type-v1 | publish/install/update | Total anunciado |
|---|---|---|---|---|---|
| `*account.Client` signed-in real (sessão selada fake + team store fake em TempDir, CentralAuth = httptest 500) | true | ✅ | ✅ | ✅✅✅ | **265** |
| Fake genérico `remote.Account` signed-in (`accountCapsProofFakeAccount`, ticket sempre erro) | — (não é token source p/ attach) | ✅ | ✅ | ❌❌❌ (gap do cast) | — |
| `Account: nil` (condição do dump do gate) | — | ❌ | ❌ | ❌❌❌ | **256** |

- Delta total observado signed-in vs dump: **+9** (256 → 265). Os cinco desta lane
  são subconjunto; outros flips account-gated existem mas **não foram enumerados**
  nesta lane (não inventar a lista).
- Mecanismo confirmado no código: `context-usage` e `conversation-delta` só
  anexam no branch `if cfg.Account != nil` de `daemon.New` (glue + producer);
  publish/install/update só com `*account.Client` signed-in via cast em
  `admin.go:325-328` → `NewMarketplaceAccountWiring` RemoteOK.
- `Router().Validate()` passa no daemon signed-in.
- **Nenhuma capability anunciada por esta lane** (só teste): os produtores
  pré-existentes é que anunciam; a lane só prova e mede.

## Testes executados (PC, focado)

```sh
cd go && gofmt -w internal/daemon/account_caps_proof_test.go
GOMAXPROCS=4 go build ./internal/daemon   # ok
GOMAXPROCS=4 go vet ./internal/daemon     # ok
GOMAXPROCS=4 go test ./internal/daemon/ -run 'TestAccountCapsProof' -count=1 -v
# --- PASS: TestAccountCapsProofSignedInDaemonAnnouncesFive (0.01s)
#     signed-in daemon announces 265 capabilities; publish/install/update/context-usage/conversation-delta=true
# --- PASS: TestAccountCapsProofGenericFakeAccountGaps (0.01s)
# --- PASS: TestAccountCapsProofNoAccountAnnouncesNoneOfFive (0.01s)
#     no-account daemon announces 256 capabilities (dump condition)
GOMAXPROCS=4 go test ./internal/daemon/ -count=1
# ok  github.com/Deivisan/OpenBot-Server/go/internal/daemon  0.084s
```

## Linhas do coordenador (opcionais — nada bloqueado)

1. **Gap do cast concreto** — `go/internal/daemon/admin.go:325-328`.
   Hoje só `*account.Client` entra no wiring de marketplace; um token source
   genérico é descartado em silêncio (provado pelo teste 2). Se o desenho
   quiser aceitar qualquer `MarketplaceRemoteTokenSource`:
   ```go
   // antes
   var accountToken teamapi.MarketplaceRemoteTokenSource
   if c, ok := d.cfg.Account.(*account.Client); ok && c != nil {
       accountToken = c
   }
   // depois (manter guard de typed-nil, ex.: helper exportado de teamapi)
   var accountToken teamapi.MarketplaceRemoteTokenSource
   if c, ok := d.cfg.Account.(teamapi.MarketplaceRemoteTokenSource); ok && c != nil {
       accountToken = c
   }
   ```
   Efeito: `TestAccountCapsProofGenericFakeAccountGaps` vira vermelho no trio —
   flip deliberado das expectativas na mesma mudança. Sem urgência: produção
   injeta o cliente real, que já passa no cast.
2. (Opcional, lado do gate) o dump de capabilities de `scripts/go-gate.sh`
   roda sem conta e subconta em ≥9; se a régua quiser o número signed-in,
   construir o dump com cliente fake signed-in (receita hermética neste teste).

## Lacunas honestas

- Os outros ~4 flips do delta +9 não foram enumerados (fora do escopo: os 5 nomeados).
- `openbot-credits-events-v1` continua NÃO anunciada signed-in (sem producer de
  créditos — correto, não é gap desta lane).
- O fake signed-in usa `httptest` loopback que recusa tudo (500): prova o
  anúncio no boot, não o fluxo de ticket/Signal (loop do glue dorme no backoff
  e morre no `Close`).

## Rascunho p/ docs/go-migration-prompt.md (Progresso)

- account_caps_proof: teste hermético em `go/internal/daemon` prova que o dump
  sem conta subconta — signed-in anuncia 265 vs 256 no dump (+9), incluindo os
  cinco `context-usage-v1`, `conversation-delta-item-type-v1`,
  `agent-publish-v1`, `agent-install-v1`, `agent-update-v1`. Gap pinado:
  publish trio exige `*account.Client` concreto (cast em admin.go), fake
  genérico só abre glue/context-usage/delta. Gate focado verde.
