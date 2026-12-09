---
lane: inventory_update
status: in_progress
model: Muse Ember 1.1 Free
session: unknown
host: pc
updated: 2026-12-09T15:11:04-03:00
---

# inventory_update — atualização de docs/go-parity-inventory.md

## Início (2026-12-09 15:11 -03:00)

- Objetivo: atualizar `docs/go-parity-inventory.md` (§4/§5/§6/§10/§11) com estado real medido agora (gate `--full` + `/tmp/opencode/caps.txt` + wiring real). Sem tocar em código, `bun/`, `rust/`, `go.mod`; sem commit/push.
- Ambiente detectado: `nproc=16`; `/sys/class/thermal` existe (detecta "phone" pelo heurístico da lane), mas brief diz host PC e máquina tem 16 cores — trado como PC conforme brief explícito. Gate pleno rodado por instrução direta do brief.
- Worktree: `/home/deivi/Projetos/OpenBot-Server-worktrees/go`, branch `go`. Árvore já suja com lanes de ondas 3–4 (não tocar).
- Regra: DONE só com rota+produtor+teste; PARTIAL para servido-não-anunciado/gated/condicional; evidência = arquivo/attach real, sem inventar.
- Próximo: rodar `./scripts/go-gate.sh --full > /tmp/opencode/inv_gate.log`, coletar `announced (dump)`, `p9`, `p10:`, FAIL/gate ok; cruzar com `caps.txt` e attach real em `daemon.go`/`routes.go`/`*_caps.go`.

## Marco gate + dump (2026-12-09 ~15:12 -03:00)

- 1ª corrida do gate: FAIL no passo gofmt (3 arquivos de outras lanes: `chat_wire_image_routes.go`, `chat_wire_contextops.go`, `uiblock_bridge_identity.go`) — parou antes do dump.
- Árvore em movimento por lanes concorrentes: build manual falhou às 15:11 em `email_wire_imap.go:1048,1095` (lane email_wire em voo); `caps.txt` de 14:49 = dump do HEAD `221cf93` (170 caps, p9 84/135, p10 123/194, gate verde segundo `wave-2026-12-09e.md`).
- 2ª corrida (`inv_gate2.log`): gofmt limpo, vet ok, `go test ./...` FAIL só em `internal/teamapi` (2 testes `email_wire`: `TestEmailWireIMAPOverPipe`, `TestEmailWireMailboxUTF7`); demais packages ok. Gate exit 1 antes do passo dump.
- Dump corrente: processo concorrente regerou `/tmp/opencode/caps.txt` às 15:11:46 com **190 caps** (árvore compilando). Snapshot congelado em `/tmp/opencode/caps_inv_snapshot.txt` (= caps.txt atual, conferido com `diff`): **announced 190 (+1 bridge-only `sync-v1`, +2 absent) · p9 86/135 = 63.7% (missing 49) · p10 127/194 = 65.5% (missing 67) · extras 66**.
- Regra adotada no doc: DONE = rota+produtor+teste+anunciado no dump medido (190); servido-não-anunciado/gated = PARTIAL; produtor pronto sem attach no daemon = MISSING com evidência do seam. Overrides mantidos: `connectors-v1`/`whatsapp-connector-v1` PARTIAL (smoke/link em aparelho), `browser-view-v1` PARTIAL (stream indisponível), live-voice PARTIAL.
- Cruzamento caps-files × daemon: attaches fiados (crm/email, wf_media/misc, misc_admin, agent_tail, announce_audit, discord, whatsapp-agent, chat_history, browser_tail, webhooks_misc, mcp_tail, providers_tail, routines_markers, agent_events, feedback via admin.go:308); wrappers prontos NÃO chamados no daemon (routines_rest, live_activity, acp_registry, hosted_sites, channel_tail, email_imap, workflow_producers, skills_tail) → linhas seguem MISSING com evidência do bloqueio.
