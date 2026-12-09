---
lane: announce_audit
status: done
model: muse-ember-1.1-free
session: ses_da406efb7ffe0xgAItikDYNli8
host: pc
updated: 2026-12-09T15:07:00-03:00
---

# Lane announce_audit

Objetivo: auditar capabilities servidas mas não anunciadas com produtor real
(rota+handler+produtor+teste) e fechar via attach novo `WithAnnounceAuditCapabilities`
em `go/internal/teamapi/announce_audit_caps.go` (prefixo único, sem editar
arquivos existentes). Gated sem produtor ficam não-anunciadas, documentadas.

Lista do brief: agent-import-v1, agent-import-v2, agent-install-v1,
agent-publish-v1, agent-update-v1, agent-turn-retry-v1, agent-usage-limit-v1,
hermes-import-v1, usage-credits-v1, sidebar-pins-v1, focus-use-v1,
host-admin-v1, host-appearance-v1, host-signal-home-v1, agent-model-inputs-v1,
agent-memory-source-v1.

## Início (2026-12-09)

- Host: 16 cores, brief diz PC → compila/testa focado (GOMAXPROCS=4).
  `/sys/class/thermal` existe aqui, mas o brief manda PC; nproc=16 confirma.
- Lido: AGENTS.md (via prompt do orquestrador/lane), inventário §10 (linha 638:
  lista served-but-unannounced) e §6 (linhas 134/183/438 podem estar
  desatualizadas vs código — auditado contra o Go atual, não só o inventário).
- Skills carregadas: golang-how-to, golang-testing, golang-safety.
- Achado inicial: já existe `agent_tail_caps.go` com attach que anuncia
  agent-import-v1/v2, agent-publish-v1, agent-install-v1 (gateada),
  hermes-import-v1, agent-update-v1, agent-turn-retry-v1, agent-usage-limit-v1
  condicionalmente, com testes em `agent_tail_test.go`. Falta auditar:
  usage-credits-v1, sidebar-pins-v1, focus-use-v1, host-admin-v1,
  host-appearance-v1, host-signal-home-v1, agent-model-inputs-v1,
  agent-memory-source-v1 — e se o daemon liga os attaches existentes.

## Auditoria (2026-12-09, contra o Go atual + fork @5221b9a)

Tabela capability | rota+handler | produtor real HOJE no daemon | teste | veredito
- agent-import-v1 | extras stage/apply/discard | NÃO (Creator nil) | agent_tail/agent_ext | gated: Creator
- agent-import-v2 | spool agent_tail_caps | NÃO (Creator nil; cadeia exige) | agent_tail_test | gated: Creator + rotas da agent_tail
- agent-install-v1 | extras install-* | NÃO (Installer nil + Gate fechado) | agent_tail_test | gated: Installer + Gate.Open()
- agent-publish-v1 | extras template-* | NÃO (Publisher nil; AgentSource sim) | agent_tail/agent_ext | gated: Publisher
- agent-update-v1 | access_routes update-marketplace | NÃO (MarketplaceUpdater nil) | agent_tail/access test | gated: updater
- agent-turn-retry-v1 | turn_retry | NÃO (daemon WithTurnRetry(nil)) | turn_retry/agent_tail | gated: TurnRetryDriver
- agent-usage-limit-v1 | settings_routes list/switch | NÃO (switcher nil; list honest-empty) | settings_limits/agent_tail | gated: UsageSwitcher
- hermes-import-v1 | extras hermes-* | NÃO (HermesCreator nil) | agent_tail_test | gated: HermesCreator
- usage-credits-v1 | usage_credits_routes | SIM (daemon: UsageCreditsFuncFromSnapshot(usage.NewReader)) | usage_credits_test | já anunciado via WithUsageCredits; attach re-confirma só com Credits!=nil
- sidebar-pins-v1 | extras pins | SIM (PinsStore JSON) | extras/admin_test | já anunciado via AddAdminRoutes; attach re-confirma só com Pins!=nil
- focus-use-v1 | computer_activity_focus | NÃO por design (Bun headless nunca anuncia; só hosted) | computer_activity_focus_test | gated deliberado: hosted mode + consumidor lastClientUseAt
- host-admin-v1 | host_admin identity | SIM condicional (account.IdentityWriter se cfg.Account é *account.Client) | host_admin_test | anuncia só com Identity!=nil (re-vincula handler)
- host-appearance-v1 | identity_writer_host_appearance | SIM condicional (mesmo IdentityWriter) | identity_writer_host_appearance_test | idem (+hook)
- host-signal-home-v1 | signal_home | NÃO (account sem list-homes; remote sem follow/preferred ticket) | signal_home_test | gated: Reader+Setter reais
- agent-model-inputs-v1 | access_routes list | NÃO (ModelInputs nil; nenhum catálogo liga) | access_defaults_test (fake) | gated: AgentModelInputsFunc de catálogo real
- agent-memory-source-v1 | memories_routes | PARCIAL (openbot/off real; hindsight/mem0 = 400 account error) | memories routes test | gated: produtor MCP hindsight/mem0 + sign-in

Os 16 contratos existem no fork @5221b9a (team-protocol/*.ts).
Conclusão: nenhum attach novo de rota é necessário — os attaches donos já
existem e o daemon já os chama; falta UM ponto de decisão final auditável.
Desenho: `WithAnnounceAuditCapabilities` declara os 16 defs (idempotente),
reanuncia SOMENTE com produtor real não-nil + toda rota com handler
(re-vinculando o handler dos caps de seam, padrão agent_tail), retorna só
os recém-anunciados, e NUNCA anuncia focus-use/memory-source.

## Entrega (2026-12-09)

Arquivos criados:
- `go/internal/teamapi/announce_audit_caps.go` (388 linhas): `WithAnnounceAuditCapabilities`,
  `AnnounceAuditDeps`, `AnnounceAuditCapabilityNames()` e os 4 nomes sem constante própria.
  Declara os 16 defs (idempotente), anuncia SOMENTE com produtor real não-nil + toda rota
  com handler, re-vincula handlers de seam (update/retry/usage-limit/model-inputs/
  usage-credits/host-admin/host-appearance/signal-home) e injeta produtores extras em
  campos nil (import-v1/v2, publish, install+Gate, hermes, sidebar-pins via Pins).
  Retorna só os recém-anunciados. focus-use-v1 e agent-memory-source-v1: nunca anuncia.
- `go/internal/teamapi/announce_audit_test.go` (304 linhas): 4 testes herméticos
  (sem produtores / produtores completos com spot-checks de dispatch / gates incompletos /
  rotas ausentes + idempotência), reusando os fakes das lanes donas.

Anunciadas (condicional ao produtor real ser ligado): agent-import-v1, agent-import-v2,
agent-publish-v1, agent-install-v1, agent-update-v1, agent-turn-retry-v1,
agent-usage-limit-v1, hermes-import-v1, usage-credits-v1, sidebar-pins-v1, host-admin-v1,
host-appearance-v1, host-signal-home-v1, agent-model-inputs-v1.
NÃO anunciadas de propósito: focus-use-v1 (Bun headless nunca anuncia; só hosted) e
agent-memory-source-v1 (hindsight/mem0 sem produtor MCP — parcial).

Testes executados no PC (2026-12-09T15:06-03:00):
- `gofmt -w announce_audit_caps.go announce_audit_test.go` OK
- `GOMAXPROCS=4 go build ./internal/teamapi` → BUILD_OK
- `GOMAXPROCS=4 go vet ./internal/teamapi` → VET_OK
- `GOMAXPROCS=4 go test ./internal/teamapi -run TestAnnounceAudit -count=1 -v` →
  PASS nos 4 (NoProducers / WithProducersAnnouncesServedSet / IncompleteProducersStayGated
  com 4 subtestes / MissingRoutesStayOffAndIdempotent), `ok ... 0.012s`.
Nota: o gate do orquestrador pegou `usage-credits/list = {"accounts":[]}` — causa era o
accountId do fake (`audit-acct`) fora do codec `^(?:default|a[0-9a-f]{16})$`; corrigido
para `a0123456789abcdef` no fake do MEU teste (handler/produtor estavam certos).

## Linhas do coordenador (fiação em shared, NÃO aplicada por esta lane)

Âncora: `go/internal/daemon/admin.go`, após o bloco do agent tail (linhas 288–293 hoje):

antes:
```go
attachedAgentTail := d.router.WithAgentTailCapabilities(teamapi.AgentTailDeps{
    Store:          d.sqlStore,
    Extras:         svc,
    ImportSpoolDir: filepath.Join(d.userData, "agent-import-v2-spool"),
})
d.logf("daemon: agent tail attached: %v", attachedAgentTail)
```

depois (acrescentar logo após):
```go
attachedAnnounceAudit := d.router.WithAnnounceAuditCapabilities(teamapi.AnnounceAuditDeps{
    Store:                  d.sqlStore,
    Extras:                 svc,
    HostIdentity:           hostIdentity,
    HostAppearance:         hostAppearance,
    OnHostAppearanceChanged: d.emitHostAppearance,
})
d.logf("daemon: announce audit attached: %v", attachedAnnounceAudit)
```

Efeito honesto hoje: com os produtores atuais, newly announced = [] (sidebar-pins,
usage-credits e host-admin/appearance já anunciam pelos attaches donos). O valor é o
ponto de decisão único: quando Creator/Publisher/Installer/HermesCreator/Retry/Updater/
Switcher/ModelInputs/SignalHomeReader+Setter reais existirem, basta passá-los aqui.
UsageCredits NÃO é passado: o seam vive local em daemon.New (`opencodeUsageSnapshot`,
daemon.go:673) e já anuncia via WithUsageCredits; passar aqui exigiria içar a variável.

## Rascunho para docs/go-migration-prompt.md (Progresso)

- announce_audit: auditoria dos 16 served-but-unannounced (§10 + agent-import-v2) contra
  Go atual e fork 5221b9a; novo `WithAnnounceAuditCapabilities` (defs idempotentes,
  anuncia só com produtor real + rota servida, re-vincula seams). Gated deliberados:
  focus-use-v1 (só hosted no Bun) e agent-memory-source-v1 (hindsight/mem0 sem MCP).
  Testes focados PASS (build/vet/test -run TestAnnounceAudit). Fiação no daemon/admin.go
  é linha do coordenador (anunciará [] hoje; ativa quando os produtores ligarem).

## Riscos/divergências

- Worktree compartilhado com lanes paralelas editando ao vivo: vet/teste oscilaram com
  erros transitórios de outras lanes (itoa em crm_email_test; sends em chat_history_test);
  na rodada final, build+vet+test PASS. Nada de arquivo alheio foi tocado.
- agent-import-v2 só anuncia se WithAgentTailCapabilities rodou antes (rotas do spool);
  ordem documentada no header do arquivo.
- Handlers extras leem campos do service ao vivo — por isso injeção em campo nil basta;
  campos já ligados nunca são substituídos.
