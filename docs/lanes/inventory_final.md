---
lane: inventory_final
status: done
model: Muse Ember 1.1 Free (opencode-go/muse-ember-1.1-free)
session: ses_da3d8ee9effeJ1gsFVVfp696ID
host: pc
updated: 2026-12-09T15:58:21-03:00
---

# inventory_final — medição final pós-ondas 6/7

## Início (2026-12-09 15:53 -03:00)

- Objetivo: atualizar `docs/go-parity-inventory.md` §4/§5/§6/§10/§11 com o estado
  medido após as ondas 6/7, usando o dump real (`/tmp/opencode/caps.txt`) e o
  código; sem inventar, sem commit/push, só docs + este relatório.
- Ambiente: `nproc=16` → PC (a lane foi despachada como PC; o gate classifica
  `nproc>8` como pc mesmo com `/sys/class/thermal` presente). Worktree
  `/home/deivi/Projetos/OpenBot-Server-worktrees/go`, branch `go`.
- Baseline no inventário (wave-4, 193 dump): DONE 155 · PARTIAL 58 · MISSING 74
  (denominador 287); p9 88/135, p10 130/194, extras 66; gate vermelho em 2
  testes `email_wire`.
- `/tmp/opencode/caps.txt` pré-existente (15:52): 243 linhas — será substituído
  pela medição do gate `--full` desta lane.
- Árvore suja com WIP de lanes irmãs (dezenas de `internal/*` modificados/novos
  + relatórios em `docs/lanes/`): se o gate falhar por isso, registro e
  reexecuto UMA vez após `go build ./...` verde, conforme o brief.

## Gate `--full` — tentativa 1 (2026-12-09 ~15:54 -03:00): EXIT 1, WIP de lane irmã

- Comando: `./scripts/go-gate.sh --full > /tmp/opencode/inv_final_gate.log 2>&1`
- `gofmt: clean`, `go vet ./...` ok (3s), `go test ./... -count=1` ok (41s,
  todas as packages `ok`, inclusive `internal/teamapi` — os 2 testes
  `email_wire` que mantinham o gate vermelho na wave-4 agora passam).
- Falhou no passo `go build hostd`:
  `internal/daemon/agents_changed_fix.go:96:6: undefined: teamapi`
  (usa `teamapi.NewReasoningApply(...)` sem importar `teamapi`; arquivo de
  lane irmã `reasoning_apply`, mtime 15:53:49, durante a medição).
- `go build ./...` reexecutado em seguida: mesmo erro (build ainda vermelho).
- Conforme o brief: reexecutar o gate UMA vez após `go build ./...` verde.
  Não corrijo arquivo Go de lane irmã (lane só docs).

## Gate `--full` — tentativas 2 e 3 (2026-12-09 ~15:56 -03:00)

- Tentativa 2 (a reexecução do brief, após build verde):
  EXIT 1 no 1º step — `gofmt: files need formatting:
  internal/webrtc/frames.go` (WIP de lane irmã, não toquei em Go).
- Dump manual equivalente (mesmos passos do script: hostd buildado, userData/
  workdir temporários, sem conta): 247 anunciadas às ~15:55 (+`mcp-sign-in-v1`,
  `mcp-sign-in-app-v1`, `memory-changes-v1`, `reasoning-efforts-v1` vs 243);
  `gofmt -l` limpo às 15:56:20 (dona do `frames.go` formatou).
- Tentativa 3 (desvio registrado: a tentativa 2 morreu antes de vet/test por
  formatação transitória já resolvida pela lane dona; árvore build+dump
  verdes): **EXIT 0 — gate `--full` VERDE** (`/tmp/opencode/inv_final_gate3.log`):
  gofmt clean, vet clean, todos os packages `ok`, build hostd ok, dump do
  próprio gate = **249 anunciadas** (`/tmp/opencode/caps.txt` 15:56:43, cópia
  `caps_inv_final_gate249.txt`), régua: **p9 120/135 = 88,9% (missing 15),
  p10 170/194 = 87,6% (missing 24), extras 82**.
  247→249: +`channel-picture-v1`, +`file-request-id-v1`, zero remoções.
  (O orquestrador registrou o mesmo 249/gate verde no `AGENTS.md` durante a lane.)

## Números finais (denominador 287; cruzamento mecânico §6 × dump 249 + §3)

- Antes (wave-4, dump 193): DONE 155 · PARTIAL 58 · MISSING 74.
- Snapshots intermediários (mecânicos, sem reclassificar servido-não-anunciado):
  228 → 175/50/62 (audit_wave6); 243 → 184/47/56 (audit_wave7/`AGENTS.md`).
- **Final (dump 249 do gate): DONE 189 · PARTIAL 51 · MISSING 47** (+ELECTRON-ONLY 7 = 294).
- DONE flips ex-wave4: 34 módulos (agents 4, memories 1, conversations 2,
  channels 1, tasks 1, routines 3, mcp 3, connectors 1, workflows 3, usage 1,
  push 0, misc 14). Overrides PARTIAL mantidos mesmo anunciados: `connectors-v1`,
  `whatsapp-connector-v1`, `browser-view-v1`.
- Reclassificação §3 (servido-não-anunciado, attaches pousaram nas ondas 6/7):
  `routine-flow-stop-v1`, `routine-run-command-v1`, `routine-results-whatsapp-v1`,
  `live-activity-push-v1`, `live-activity-push-android-v1`,
  `push-notification-workflows-v1`: MISSING→PARTIAL (6). Por isso PARTIAL/MISSING
  diferem do snapshot mecânico do `AGENTS.md` (243: 47/56) com o mesmo DONE.
- `email-v1`: 8/9 strings anunciadas, core `email-v1` fora → PARTIAL (ANY).
  `crm-v1`/`email-drafts-v1` seguem fora → módulo PARTIAL.

## Marcos

- [x] Início: ambiente detectado, inventário lido (§1–§12), relatório aberto.
- [x] Gate `--full` tentativa 1: vermelho só no build (WIP irmã, acima).
- [x] Gate `--full` tentativa 3: **EXIT 0, 249 anunciadas** (dump do gate).
- [x] §4/§5/§6/§10/§11 atualizados com números reais (+cabeçalho/§1/§1.1/§8 por consistência).
- [x] Diff conferido (só docs desta lane) e relatório concluído.

## Conclusão (2026-12-09 ~15:58 -03:00)

### 1. Arquivos criados/alterados

- `docs/lanes/inventory_final.md` — este relatório (criado no início; o
  orquestrador o capturou no commit `57e9dcc` no meio da lane; esta conclusão
  fica como modificação unstaged para o commit seguinte).
- `docs/go-parity-inventory.md` — atualização final: cabeçalho, §1 (totais),
  §1.1 (régua Bun), §4 (249/gate verde/condicionais), §5 (por área),
  §6 (34 flips DONE + 6 MISSING→PARTIAL + evidências com arquivo:linha das
  fiações reais + nota waves 6/7), §8 (`agent-import-v2`,
  `provider-many-accounts-v2` DONE), §10 reescrita (12 itens), §11 (final update).
  §1/§4/§5/§6-linhas/§8-linhas entraram no commit `57e9dcc`; nota §6, nota §8,
  §10, §11 e ajustes de redação ficaram unstaged no working tree.

### 2. Implementado vs. adiado/bloqueado

- Implementado (docs): inventário re-medido sobre o dump do gate (249),
  `DONE 189 · PARTIAL 51 · MISSING 47` (287; antes wave-4: 155/58/74 @193).
  p9 120/135 (88,9%), p10 170/194 (87,6%), extras 82. Áreas que fecharam ou
  avançaram estão em §5/§6 com evidência arquivo:linha verificada no código
  (daemon attaches, wiring files) — nada promovido só por estar no dump sem
  produtor fiado conferido.
- Esta lane **não anunciou capability nenhuma** (só docs): os anúncios medidos
  são das lanes irmãs waves 6/7 já fiadas; nenhuma capability foi anunciada
  sem rota+produtor+teste por esta lane.
- Adiado (registrado em §10, com evidência): media workflows ×11 (sem
  generator), host lifecycle destrutivo (decisão do dono), providers gated
  (lock opencode), crm/email core strings, *_analytics schema, agent-event
  feeds, conversation-delta Lote C, context-usage, browser vault tails,
  queue-hold, misc-admin seams (Models/Steering/wallet/custom-agents).

### 3. Linhas do coordenador

- Nenhuma fiação Go necessária (lane só docs; zero arquivos Go tocados).
- Commit seguinte do orquestrador: `git add docs/go-parity-inventory.md
  docs/lanes/inventory_final.md` (diff restante vs `57e9dcc`).
- Opcional (arquivo do orquestrador): a linha de estado no `AGENTS.md` cita o
  snapshot mecânico 184/47/56 @243; o inventário final (§3) é 189/51/47 @249 —
  atualizar a linha ou rotulá-la como snapshot intermediário.

### 4. Testes escritos e executados

- `./scripts/go-gate.sh --full` ×3: (1) EXIT 1 no build hostd
  (`agents_changed_fix.go:96 undefined: teamapi`, WIP irmã `reasoning_apply`);
  (2) EXIT 1 no gofmt (`webrtc/frames.go`, WIP irmã — não editei Go);
  (3) **EXIT 0** — gofmt clean, vet clean, `go test ./... -count=1` tudo `ok`,
  build hostd ok, dump do gate = 249 (`/tmp/opencode/inv_final_gate3.log`,
  `caps.txt` 15:56:43; régua p9 120/135, p10 170/194, extras 82).
- Dump manual equivalente intermediário: 247 @~15:55 (diff +4 vs 243 conferido).
- Recontagem mecânica pós-edição (`/tmp/opencode/inv_final_x.py`, §6×249):
  OLD==NEW 195/51/55+7E (308 linhas incl. §8) ⇒ §6: 189/51/47 — estável,
  zero flips pendentes. Antes/depois por área em §5.
- Nenhum teste Go novo (lane de docs/medição).

### 5. Rascunho para `docs/go-migration-prompt.md` (Progresso)

> - 2026-12-09 — Waves 6/7 fechadas e medidas: `scripts/go-gate.sh --full`
>   verde, 249 anunciadas (p9 120/135 = 88,9%; p10 170/194 = 87,6%); inventário
>   287 em DONE 189 · PARTIAL 51 · MISSING 47 (`docs/go-parity-inventory.md`
>   §4–§6/§10–§11; lane `inventory_final`).

### 6. Riscos/divergências honestas

- Delta de régua documentado (§10 item 12d): mecânico puro daria PARTIAL 45 ·
  MISSING 53 (mesmo DONE 189); os 6 módulos routines/push servido-não-anunciado
  são PARTIAL pela definição §3 do próprio inventário, com evidência linha a
  linha. Se o orquestrador preferir a régua mecânica, são 6 linhas de §6.
- Marcadores event-only anunciados sem smoke em device (create-operation/
  welcome, queue-welcome, família chat-history/compact/reset via
  ContextSessionWiring); attaches duplicados de welcome/queue-welcome no log
  do dump (idempotente; dedup recomendado).
- A árvore se moveu durante a lane (243→247→249 em minutos; commit `57e9dcc`
  no meio, capturando parte desta edição): números ancorados no dump do gate
  das 15:56:43. Fiação posterior ao commit exige novo dump para promover linhas.
- §9 (baseline routes) não re-auditada — fora das seções do brief; as linhas
  de baseline-markers/providers ali ficaram stale (markers hoje anunciados).
  Follow-up opcional de 1 linha em §9.
- §12 mantém caveats históricos (nota wave-4); o estado corrente é §10 item 12.
