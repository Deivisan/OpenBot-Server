---
lane: baseline_docs
status: done
model: Muse Ember 1.1 Free
session: unknown
host: pc
updated: 2026-12-09T15:32:45-03:00
---

# Lane baseline_docs — regenerar docs/bun-proposed-capabilities.md

## Início

- Host: PC (brief; nproc=16, worktree `/home/deivi/Projetos/OpenBot-Server-worktrees/go`, branch `go`).
- Objetivo: atualizar `docs/bun-proposed-capabilities.md` com números/listas reais medidos agora; lane `baseline_extras` apontou stale 166 caps/49 extras → 195/68 (dump 15:15:37, HEAD 7cb226d à época; HEAD atual `f9d7b40`).
- Método preservado; só regenerar a partir de script/registry (`scripts/go-gate.sh --full`, `/tmp/opencode/caps.txt`, `scripts/go-capability-coverage.py`, tabela `go/internal/teamapi/baseline_extras_caps.go` / `docs/lanes/baseline_extras.md`). Não inventar proposto.
- Editar apenas docs: `docs/bun-proposed-capabilities.md` e este relatório. Sem código/commit.
- Árvore suja por outras lanes — não tocar.

## Marcos

- [x] Início + leitura AGENTS.md, bun-proposed atual, baseline_extras (md+go)
- [x] Rodar gate --full e capturar números/dump frescos (com ressalva abaixo)
- [x] Reconciliar dump novo vs tabela baseline_extras (68) e vs listas atuais
- [x] Editar docs/bun-proposed-capabilities.md (contagens, missing, extras, full table)
- [x] Verificar diff só-docs e fechar relatório

## Números antes (doc wave c)

- Go announces 166 (167 com remote bridge); p9 80/135 (59.3%), p10 119/194 (61.3%).
- Missing: p9 55, p10 75. Extras: p9 73, p10 49.
- Bônus de stale encontrado: contagens por área do doc antigo não batiam
  com os bullets (ex.: `misc (25)` tinha 19 bullets, `baseline (35)`
  tinha 23) e as linhas `announced` da full table somavam 165, não 166.

## Execução do gate e do dump (evidência)

- `./scripts/go-gate.sh --full > /tmp/opencode/baseline_docs_gate.log 2>&1`
  → **EXIT 1**: gofmt limpo, `go mod verify` ok, `go vet ./...` ok, mas
  `go test ./...` estourou o timeout de 600s no package `teamapi`
  (deadlock em `TestFinishedAttachHookDelivers`, lane paralela
  `finished_attach`, arquivo editado no meio da corrida às 15:30:58).
  O gate morreu **antes** dos steps de build/dump; todos os demais
  packages passaram. O gate completo é do orquestrador — não reli o
  deadlock alheio.
- Dump fresco pelos **mesmos comandos verbatim** dos steps finais do
  `go-gate.sh` (linhas 66–77), sobre a working tree do momento
  (HEAD `f9d7b40` + attaches não commitados de lanes paralelas):
  `go build -trimpath -o /tmp/opencode/go-hostd ./cmd/openbot-go-hostd`
  ok; `go-hostd --dump-capabilities` com userData/workdir descartáveis
  → `/tmp/opencode/caps.txt` (**206 caps, 15:31:54 -03:00**; snapshot
  anterior preservado em `/tmp/opencode/caps_before_baseline_docs_195.txt`).
- Régua: `python3 scripts/go-capability-coverage.py /tmp/opencode/caps.txt`
  → **announced 206 (+1 bridge-only, +2 absent markers); p9 95/135 =
  70,4% (missing 40); p10 138/194 = 71,1% (missing 56); extras 71.**
  Re-rodada após a edição do doc: idêntica (a full table regenerada é
  a fonte da régua; 206 linhas `announced` conferem com o dump).

## Reconciliação (sem invenção)

- Dump 15:15 (195) → dump 15:31 (206): +11 caps desde a auditoria
  `baseline_extras`: `acp-registry-v1`, `agent-create-model`,
  `agent-create-operation-v1`, `agent-import-v1`, `agent-import-v2`,
  `agent-welcome-v1`, `direct-messages`, `email-domain-rules-v1`,
  `email-multi-account-v1`, `hermes-import-v1`, `queue-welcome-v1`.
  Nenhuma regressão (nenhuma cap do dump de 195 saiu).
- Vs. doc wave c (166): **19 flips** de linhas existentes para
  `announced` (agent-activity, agent-create-model,
  agent-create-operation-v1, agent-import-v1, agent-import-v2,
  agent-welcome-v1, bitwarden-connector-v1, direct-messages,
  discord-access-v1, hermes-import-v1, installed-skills,
  onepassword-connector-v1, password-managers-v1, queue-welcome-v1,
  quiet-turn-v1, user-answer-turn-v1, vault-member-save-v1,
  whatsapp-agent-connector-v1, whatsapp-status-reactions-v1) e
  **22 linhas novas** na full table (Bun p9/p10 = `—`, Go = announced;
  área tomada da seção §6 de `docs/go-parity-inventory.md`).
- Extras p10 = **71** = 68 auditados e pinados em
  `baseline_extras_caps.go` (subconjunto exato, verificado por script)
  + 3 anunciados depois da auditoria (`acp-registry-v1`,
  `email-domain-rules-v1`, `email-multi-account-v1`; attaches visíveis
  nos logs do dump). Esses 3 **não** ganharam veredito novo — o doc os
  lista como announced/DONE com nota explícita de que falta a
  re-auditoria por-capability antes de crescer a tabela pinada.
- Missing p10 regenerado por área a partir da full table (sufixo
  MISSING = `missing`, PARTIAL = `served-unannounced`, sem sufixo =
  `not-in-inventory`); missing só-p10: 20 → **16**. Conjuntos
  propostos intocados: p9 135 / p10 194 (colunas Bun da full table;
  nada proposto foi inventado — o script de cobertura lê essas
  colunas do próprio doc).
- `agent-analytics`/`host-analytics` seguem fora do dump (nota do
  migration v15 preservada, verificada no dump fresco).

## Arquivos alterados (só docs)

1. `docs/bun-proposed-capabilities.md` — cabeçalho (update 2026-12-09d),
   tabela de contagens, "Missing at protocol 10 (56)" por área,
   "Missing at protocol 10 only (16)", "Go extras … protocol 10 (71)"
   e coluna Go da full table (19 flips + 22 linhas novas). Método,
   pin `5221b9a222` e colunas Bun preservados verbatim.
2. `docs/lanes/baseline_docs.md` — este relatório.

Gerador descartável usado: `/tmp/opencode/regen_baseline_docs.py`
(fora do repo; recusa rodar se uma cap antes announced sumir do dump).

## Testes executados (PC)

- `./scripts/go-gate.sh --full` — FAIL alheio ao doc: timeout de 600s
  em `internal/teamapi` (`TestFinishedAttachHookDelivers`, goroutine
  em `finished_attach_test.go:421`/`push_wire_workflow.go:202`);
  gofmt/vet limpos e demais packages ok. Log:
  `/tmp/opencode/baseline_docs_gate.log`. Não re-executei o gate
  completo (é do orquestrador; a lane `finished_attach` estava
  editando o arquivo durante a corrida).
- `python3 scripts/go-capability-coverage.py /tmp/opencode/caps.txt`
  — antes e depois da edição: 206 / p9 95/135 / p10 138/194 /
  extras 71 (consistente).
- `GOMAXPROCS=4 go test ./internal/teamapi -run TestBaselineExtras -count=1 -timeout 90s -v`
  — **PASS** (2 testes: integridade da tabela de 68 + extras fora dos
  conjuntos propostos lidos do doc novo). `-run` focado: não roda o
  teste travado da lane paralela.

## Linhas do coordenador

Nenhuma de código. Só registro para a próxima auditoria:

1. `go/internal/teamapi/baseline_extras_caps.go` — os 3 extras novos
   (`acp-registry-v1`, `email-domain-rules-v1`, `email-multi-account-v1`)
   precisam de veredito (gate Bun/produtor) antes de entrar na tabela
   pinada de 68; até lá o doc declara a pendência.
2. Re-rodar `./scripts/go-gate.sh --full` quando a lane
   `finished_attach` fechar — a árvore segue se movendo (o dump pode
   andar de novo; esta medição está congelada às 15:31:54 -03:00).

## Rascunho para docs/go-migration-prompt.md (Progresso)

> baseline_docs: `docs/bun-proposed-capabilities.md` regenerado do
> dump fresco (206 caps, 15:31 -03:00, HEAD f9d7b40 + working tree):
> p9 95/135 (70,4%), p10 138/194 (71,1%), missing p10 56, extras p10
> 71 (68 auditados em baseline_extras + 3 pós-auditoria a re-auditar).
> Gate --full falhou por deadlock alheio em teamapi
> (finished_attach); dump+coverage dos steps finais do gate ok.

## Riscos/divergências honestas

- A árvore tinha lanes paralelas escrevendo durante a medição
  (ex.: `finished_attach_test.go` às 15:30:58): o número 206 é
  fotografia de 15:31:54, não promessa de estabilidade.
- Os 3 extras pós-auditoria estão anunciados no dump (logo com
  attach/produtor roteado), mas sem o cruzamento registry/switch/
  headless que a lane `baseline_extras` fez nos 68.
- Áreas das 22 linhas novas da full table vêm das seções do
  inventário §6 (ex.: `remote-chat-content-v1` → `remote-screen`,
  `email-*` → `crm/email`), não de uma taxonomia nova.
