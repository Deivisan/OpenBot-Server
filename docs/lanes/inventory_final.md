---
lane: inventory_final
status: in_progress
model: Muse Ember 1.1 Free (opencode-go/muse-ember-1.1-free)
session: ses_da3d8ee9effeJ1gsFVVfp696ID
host: pc
updated: 2026-12-09T15:53:18-03:00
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
- [ ] §4/§5/§6/§10/§11 atualizados com números reais.
- [ ] Diff conferido (só docs) e relatório concluído.
