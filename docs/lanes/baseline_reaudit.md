---
lane: baseline_reaudit
status: done
model: Muse Ember 1.1 Free
session: unknown
host: pc
updated: 2026-12-09T15:57:58-03:00
---

# Lane baseline_reaudit — reauditoria da tabela pinada de extras

## Início

- Host: PC (brief do orquestrador; nproc=16, worktree
  `/home/deivi/Projetos/OpenBot-Server-worktrees/go`, branch `go`,
  HEAD `943ae44` wave5 — a árvore segue suja com lanes paralelas, não tocar).
  O teste `test -d /sys/class/thermal` do brief também é verdade em PC x86;
  prevalece o brief + caminho de worktree de PC (precedente `baseline_extras`).
- Objetivo: reauditar `go/internal/teamapi/baseline_extras_caps.go` (68 extras
  pinados, dump 195/15:15) contra o dump atual e adicionar os 3 extras novos
  nomeados (`acp-registry-v1`, `email-domain-rules-v1`, `email-multi-account-v1`)
  mais quaisquer outros que entraram desde a auditoria, com veredito e teste
  de integridade. Criar/editar APENAS `baseline_reaudit_*` em
  `go/internal/teamapi/` (+ este relatório); NÃO editar
  `baseline_extras_caps.go`.
- Dump atual consumido: `/tmp/opencode/caps.txt` (243 caps, 15:52 -03:00;
  idêntico a `caps_inv_final_pre_gate.txt`). Régua
  `scripts/go-capability-coverage.py` sobre ele: **243 anunciados;
  p9 117/135, p10 166/194; extras vs p10 = 80** (68 pinados + 12 novos).
  Tentativa de dump fresco via build do daemon será registrada; se WIP
  alheio bloquear, prevalece este `caps.txt` congelado (brief).
- Os 12 candidatos (dump − p10 − pinados, computado por script):
  `acp-registry-v1`, `email-domain-rules-v1`, `email-files-v1`,
  `email-multi-account-v1`, `email-suggest-v1`, `email-sync-v1`,
  `mcp-access-v1`, `mcp-servers-v1`, `routine-results-v1`,
  `workflows-chats-v1`, `workflows-github-v1`, `workflows-portable-v1`.
  Nenhum dos 68 pinados saiu do dump nem virou proposto (verificado).
- Método por candidato (fork `~/Projetos/openbot-0850` @ pin 5221b9a):
  registry `current.ts` (existe? const/literal? since?), switch
  `#servedCapabilities` (gate/option), headless `main.ts` (option ausente?),
  desktop `application-services.ts` (option presente?), e no Go o sítio de
  anúncio + produtor real + teste hermético. Vereditos planejados:
  `ahead` | `marker` | `indevido` | `proposed-outro-protocolo` |
  `baseline-literal` (mesma taxonomia de `baseline_extras.md`).
- Artefato planejado: `go/internal/teamapi/baseline_reaudit_caps.go`
  (tabela dos 12 com veredito/gate/since + helpers puros, sem anunciar nada)
  e `baseline_reaudit_test.go` (integridade da tabela nova + união com a
  pinada cobre exatamente os extras do dump congelado + nenhum proposto).

## Marcos

- [x] Início + recomputação dos extras (80 no dump de 243; **82 no dump
  fresco de 249** — as ondas 6/7 fecharam durante esta lane)
- [x] Cruzamento fork (registry/switch/headless/desktop) dos 14
- [x] Cruzamento Go (anúncio/produtor/teste) dos 14
- [x] Tabela de vereditos no relatório
- [x] Artefato `baseline_reaudit_*` (tabela + teste de integridade)
- [x] gofmt/build/vet/test focados; relatório final PT-BR

## Dump fresco (esta lane, PC)

- `cp /tmp/opencode/caps.txt /tmp/opencode/caps_before_baseline_reaudit_243.txt`
  (snapshot de 243 preservado), depois os comandos verbatim do gate:
  `go build -trimpath -o /tmp/opencode/go-hostd ./cmd/openbot-go-hostd` (ok,
  `GOMAXPROCS=4`) + `--dump-capabilities` com userData/workdir descartáveis →
  `/tmp/opencode/caps_fresh_reaudit.txt` (**249 caps**). `diff` contra o
  `caps.txt` do momento: **idêntico** (o orquestrador regenerou o arquivo ao
  fechar as ondas 6/7 com gate `--full` verde — AGENTS.md "Estado Go medido").
  Régua sobre o dump: **249 anunciados (+1 bridge-only, +2 absent markers);
  p9 120/135 (88,9%); p10 170/194 (87,6%); extras vs p10 = 82**.
  Log do dump confirma attaches reais, ex.:
  `email IMAP capabilities announced: [email-suggest-v1 email-files-v1
  email-sync-v1 email-domain-rules-v1 email-multi-account-v1]`.
- Delta vs pinados (68): **14 novos** = os 3 nomeados (`acp-registry-v1`,
  `email-domain-rules-v1`, `email-multi-account-v1`) + `email-files-v1`,
  `email-suggest-v1`, `email-sync-v1` (ausentes já no dump de 243),
  `mcp-access-v1`, `mcp-servers-v1`, `routine-results-v1`,
  `workflows-chats-v1`, `workflows-github-v1`, `workflows-portable-v1`
  (idem) e `mcp-sign-in-v1`, `mcp-sign-in-app-v1` (entraram entre 243 e 249).
  Nenhum dos 68 pinados saiu do dump nem virou proposto; nenhum dos 14 está
  proposto em p9/p10 (p9 ⊂ p10).

## Vereditos dos 14 (fork @ 5221b9a; Go = sítio do produtor)

Todos têm const no registry (`current.ts`; `mcp-servers-v1` é const de
`ipc-mcp-servers.ts`, placement `ALL_BOOTSTRAP`→since 1 — não é literal
baseline fabricado) e case explícito em `#servedCapabilities` gateado em
option que o headless (`packages/server-headless/src/main.ts:1088`) não
passa e o desktop (`src/main/application-services.ts`) passa: logo Bun
desktop anuncia, headless não — legítimo "à frente" (§1.1), como os 68.
Headers antigos em `mcp_admin.go`/`mcp_wire.go`/`crm_email_wire_caps.go`/
`wf_misc_caps.go` ("stay unannounced") estão **stale** — superados pelas
lanes de produtor (`mcp_signin_*`, `email_attach_wiring`/`email_sync_attach`/
`email_suggest_attach`, `workflow_producers_*`) e pelo dump atual.

| # | capability | since | gate Bun | classe | produtor Go (teste hermético) |
|---|---|---|---|---|---|
| 1 | `acp-registry-v1` | 7 | `admin.acpRegistry` | ahead | `teamapi/acp_registry_wire.go` (Dir+Catalog+Installer+Agents reais; `acp_registry_wire_test.go`) |
| 2 | `email-domain-rules-v1` | 10 | `email` | ahead | IMAP wiring `email_attach_wiring.go` Dial+Access (`email_imap_test.go` DomainRuleSet) |
| 3 | `email-files-v1` | 10 | `email` | ahead | resolver IMAP part `email_imap_handlers.go` + REF `remote/email_files_ref.go` (`email_files_test.go`) |
| 4 | `email-multi-account-v1` | 10 | `email` | ahead | Dial+SMTP verify `email_attach_wiring.go` (`TestEmailIMAPAddAccountVerify`) |
| 5 | `email-suggest-v1` | 10 | `email` | ahead | modelo via `email_suggest_attach.go`/`turns` driver (`email_suggest_attach_test.go`) |
| 6 | `email-sync-v1` | 10 | `email` | ahead | watcher+tracker+emitter `email_sync_attach.go` (`email_sync_watcher_test.go`) |
| 7 | `mcp-access-v1` | 9 | `mcpServers+mcpAccess` | ahead | store CRUD+access `mcp_producers_impl.go` (attach só anuncia com store carregado) |
| 8 | `mcp-servers-v1` | 1 | `mcpServers` | ahead | base routes `mcp_tail_caps.go`+store (`mcp_wire_test.go`); headless passa `mcpServers: () => []` só ao AgentService, nunca ao TeamApiServer |
| 9 | `mcp-sign-in-app-v1` | 7 | `mcpServers+mcpSignIns` | ahead | máquina OAuth `mcp_signin_oauth.go`+`mcp_signin_attach.go` (`mcp_signin_test.go`) |
| 10 | `mcp-sign-in-v1` | 1 | `mcpServers+mcpSignIns` | ahead | idem (placement `ALL`→since 1) |
| 11 | `routine-results-v1` | 7 | `admin.routineResults` | ahead | `workflow_producers_routines.go` 3 rotas (`TestWorkflowProducersRoutineResults`) |
| 12 | `workflows-chats-v1` | 9 | `workflows+admin.routineResults` | **marker** | zero-route (módulo só exporta a const); anuncia iff workflows+routineResults (`workflow_producers_caps.go:115`) |
| 13 | `workflows-github-v1` | 9 | `workflows.github` | ahead | `workflow_producers_github.go` (`TestWorkflowProducersGitHub*`) |
| 14 | `workflows-portable-v1` | 10 | `workflows.files` | ahead | exporter `workflow_producers_portable.go` (`TestWorkflowProducersPortable*`) |

- Indevidos: **0**. Nenhum dos 14 é anunciado sem produtor — cada attach
  anuncia só com o produtor não-nil (gates `wired()`/`With*` documentados
  nos headers) e o dump de 249 os traz anunciados. Nenhum flip de anúncio;
  `baseline_reaudit_*` é tabela-pinada + guard, sem mudar comportamento.
- Divergências honestas que não mudam veredito: `email-domain-rules-v1`/
  `email-multi-account-v1` dependem dos seams IMAP (Dial/Access/SMTP)
  ligados no daemon (log do dump confirma); `mcp-sign-in*` depende do
  browser opener (sem opener, a máquina falha por-flow honestamente, sem
  fake success — `mcp_signin_attach.go`); `workflows-chats-v1` é marker
  intencional, não rota.

## Arquivos criados

1. `go/internal/teamapi/baseline_reaudit_caps.go` — tabela pinada dos
   14 extras novos (`BaselineExtra` reusado de `baseline_extras_caps.go`:
   nome/classe/gate Bun/since) + `BaselineReauditExtras()`,
   `BaselineReauditExtraNames()`, `BaselineReauditUnionNames()`
   (68+14=82 ordenada) e `BaselineReauditIndevidos()` (vazio). Não
   anuncia nem fia nada.
2. `go/internal/teamapi/baseline_reaudit_test.go` — 3 testes herméticos:
   integridade/linhas exatas da tabela de 14, disjunção+união de 82 com
   a pinada de 68, e nenhum dos 14 proposto em p9/p10 no doc.
3. `docs/lanes/baseline_reaudit.md` — este relatório.

Nota de processo: o orquestrador commitou um snapshot destes arquivos
no commit `57e9dcc` (waves 6–7, 249 caps) durante a lane; esta seção
final é o delta sobre esse snapshot. Nenhum commit/push feito pela lane.
`baseline_extras_caps.go` não foi tocado (diff vazio conferido).

## Testes executados (PC, focados em `go/`)

- `gofmt -w internal/teamapi/baseline_reaudit_caps.go internal/teamapi/baseline_reaudit_test.go` — ok
- `GOMAXPROCS=4 go build ./internal/teamapi` — **ok**
- `GOMAXPROCS=4 go vet ./internal/teamapi` — **ok**
- `GOMAXPROCS=4 go test ./internal/teamapi -run 'TestBaselineReaudit|TestBaselineExtras' -count=1 -v`
  — **PASS** (5 testes: 2 pinados + 3 novos, 0.015s)
- `GOMAXPROCS=4 go test ./internal/teamapi -count=1 -timeout 240s` — **ok** (4.838s)
- Dump fresco: build do hostd + `--dump-capabilities` ok, 249 caps,
  idêntico a `/tmp/opencode/caps.txt`; régua
  `scripts/go-capability-coverage.py` → p9 120/135, p10 170/194,
  extras 82. Gate `--full` completo não rodado pela lane (é do
  orquestrador; ele já reportou verde nas ondas 6/7).

## Linhas do coordenador

Nenhum flip de código/anúncio (0 indevidos). Para o fechamento:

1. `go/internal/teamapi/baseline_extras_caps.go` (opcional, sua
   discrição): fundir as 14 linhas de `baselineReauditExtras`
   (`baseline_reaudit_caps.go`) na tabela pinada de 68, atualizar
   contagens no header ("68", linhas 9–15/61–62 viram 82/249) e
   apagar `baseline_reaudit_*` no mesmo batch — ou manter o addendum
   como está (união já testada). Não fazer os dois em metades.
2. `docs/bun-proposed-capabilities.md` — regenerar contagens/lista de
   extras do dump de 249 (doc está no snapshot de 206/71):
   extras p10 = **82**. Via `scripts/go-capability-coverage.py` sobre
   dump novo, como na lane `baseline_docs`.
3. Headers stale (só comentário, sem urgência):
   `mcp_admin.go:43-44`, `mcp_wire.go:37`, `mcp_producers_attach.go:20-27`,
   `crm_email_wire_caps.go:30-49`, `wf_misc_caps.go:38-60` ainda dizem
   "stay unannounced" para caps que o dump de 249 anuncia com
   produtor. Atualizar quando tocar esses arquivos.

## Rascunho para docs/go-migration-prompt.md (Progresso)

> baseline_reaudit: tabela pinada de extras (`baseline_extras_caps.go`,
> 68) re-auditada contra o dump fresco de 249 caps (build+dump da lane,
> idêntico ao `caps.txt`; régua p9 120/135, p10 170/194): extras vs p10
> = 82, ou seja **14 novos** — os 3 nomeados (`acp-registry-v1`,
> `email-domain-rules-v1`, `email-multi-account-v1`) + `email-files-v1`,
> `email-suggest-v1`, `email-sync-v1`, `mcp-access-v1`, `mcp-servers-v1`,
> `mcp-sign-in-v1`, `mcp-sign-in-app-v1`, `routine-results-v1`,
> `workflows-chats-v1` (marker), `workflows-github-v1`,
> `workflows-portable-v1` — todos ahead legítimos (registry + gate
> `#servedCapabilities` off no headless/on no desktop + produtor Go
> real com teste), 0 indevidos. Artefato `baseline_reaudit_*`:
> tabela-pinada dos 14 + testes de integridade/união/propostos;
> `baseline_extras_caps.go` intacto. Snapshot dos arquivos entrou em
> `57e9dcc` (waves 6–7) durante a lane.

## Riscos/divergências honestas

- O número 82/249 é fotografia do dump de 15:56 -03:00 (idêntico ao
  `caps.txt` do gate verde das ondas 6/7). Se o dump andar, o teste
  de união (82 cravado) falha de propósito — é o gatilho de
  re-auditoria, não fragilidade acidental.
- `workflows-chats-v1` classificado `marker`: não tem rota própria;
  anuncia só com workflows+routineResults servidos. Se uma futura
  auditoria preferir tratá-lo como ahead, a mudança é de 1 linha na
  tabela + 1 no teste.
- Produtor declarado ≠ produtor perfeito: `email-domain-rules`/
  `email-multi-account` dependem dos seams IMAP ligados; `mcp-sign-in*`
  depende de opener de browser no aparelho (falha honesta por flow).
  Registrado nos headers dos produtores e aqui; nenhum veredito
  "ahead" esconde essas condições.
- Headers stale de produtor (item 3 das linhas do coordenador) podem
  induzir o próximo leitor a "desanunciar" — o dump + esta tabela são
  a evidência contrária.
