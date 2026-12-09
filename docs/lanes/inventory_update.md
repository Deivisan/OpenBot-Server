---
lane: inventory_update
status: done
model: Muse Ember 1.1 Free
session: unknown
host: pc
updated: 2026-12-09T15:15:57-03:00
---

# inventory_update — atualização de docs/go-parity-inventory.md

## Início (2026-12-09 15:11 -03:00)

- Objetivo: atualizar `docs/go-parity-inventory.md` (§4/§5/§6/§10/§11) com estado real medido agora (gate `--full` + `/tmp/opencode/caps.txt` + wiring real). Sem tocar em código, `bun/`, `rust/`, `go.mod`; sem commit/push.
- Ambiente detectado: `nproc=16`; `/sys/class/thermal` existe (detecta "phone" pelo heurístico da lane), mas brief diz host PC e máquina tem 16 cores — tratado como PC conforme brief explícito. Gate pleno rodado por instrução direta do brief.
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

## Conclusão (2026-12-09 15:15 -03:00)

### Arquivos alterados (só doc; zero código, zero commit)

- `docs/go-parity-inventory.md` — §1/§1.1/§4/§5/§6 (74 linhas de codec + headers de área)/§8 nota/§9 nota/§10 reescrito/§11 nota wave-4/§12 caveat novo.
- `docs/lanes/inventory_update.md` — este relatório.

### Números antes/depois (denominador 287)

| Medição | Antes (`d79126b` / §4 velho) | HEAD `221cf93` | Agora (dump 15:13) |
|---|---|---|---|
| Anunciadas (dump s/ conta) | 127 / 166 (§4) | 170 | **193** (+1 bridge `sync-v1` = 194; +2 absent markers) |
| p9 (Bun-proposed) | 56/135 · 41,5% | 84/135 · 62,2% | **88/135 · 65,2%** (missing 47) |
| p10 | 80/194 · 41,2% | 123/194 · 63,4% | **130/194 · 67,0%** (missing 64) |
| §6 DONE/PARTIAL/MISSING | 134/49/104 | — | **155/58/74** (+7 ELECTRON-ONLY = 294) |
| Servido c/ PARTIAL (p9/p10) | 63/89 | — | 99 (73,3%) / 143 (73,7%) — script §6×proposed |
| Extras vs p10 | 49 | 50 | 66 |

Gate rodado 2× nesta lane: 1ª FAIL gofmt (3 arquivos de outras lanes, antes do dump); 2ª gofmt+vet ok, `go test ./...` FAIL só em `internal/teamapi` — 2 testes `email_wire` (`TestEmailWireIMAPOverPipe`, `TestEmailWireMailboxUTF7`); demais packages ok (`inv_gate2.log`). Dump 193 veio de build+dump com árvore compilando (snapshot `/tmp/opencode/caps_inv_snapshot193.txt`).

### Áreas §6 atualizadas (evidência = arquivo real)

- **DONE ×21**: password-managers, 1Password, Bitwarden, discord-access, whatsapp-agent, whatsapp-status-reactions, workflows-media-v1, workflows-step-settings, markers workflows-agent-files/answers/channels, remote-chat-content, cache-expiry-compaction, context-compaction-sizes, prompt-cache-ttl(+pi), user-answer-turn, webhook-domain/sender-secret/tests, quiet-turn, vault-member-save. (connectors 2→8 DONE; workflows 3→8; misc 14→22; vault 2→3; remote-screen 0→1.)
- **PARTIAL ×11** (servido-não-anunciado/gated): crm-v1, email-v1 (módulo; dump traz só order/templates/signature-cards), email-drafts, chat-history, message-client-id, context-compact, context-reset, media-approval-choice, webhook-agent-secret, feedback-withdraw [+ §8 agent-import-v2 → PARTIAL].
- **Evidence-only** (status mantido, seam real citado): routines flows/flow-stop/recovery/results/run-command, live-activity ×2 + push-workflows, portable/github/chats/presence, media catalog/markers, acp-registry, hosted-sites, misc-admin gated (model-visibility/steering/custom-agents/near-wallet), channel-picture, delta-item-type, prompt-detail/multi, reasoning-efforts, context-usage, agent-background-work/welcome, mcp tail, providers marker, ui-block facets ×5, whatsapp-working-message.
- **Não promovidos de propósito**: wrappers prontos mas não chamados no daemon no momento do dump (routines_rest, live_activity, acp_registry, hosted_sites, channel_tail, email_imap, workflow_producers, skills_tail) seguem MISSING — §3 exige rota alcançável no daemon como fiado. Overrides mantidos: `connectors-v1`/`whatsapp-connector-v1` PARTIAL (anunciadas+servidas; smoke/link em aparelho pendente), `browser-view-v1` PARTIAL (9 strings anunciadas; stream indisponível).

### Anúncio condicional vs só servido (explícito no §4)

- Condicional (dump só vê com a condição): `sync-v1` (bridge logada), whatsapp-agent (transport live), whatsapp-status (engine), discord-access (gate no ingress), misc-admin settings (Dir; visibility/steering com seams off), analytics (schema v15 — NÃO atingida no dump).
- Só servido (PARTIAL): crm/email base, família chat-history/context, media-approval-choice, webhook-agent-secret, feedback-withdraw, MCP/providers gated, cluster agent-tail.

### Linhas do coordenador

Nenhuma (lane doc-only). Pendências do orquestrador ao fechar a onda: (1) corrigir os 2 testes `email_wire` e rodar `./scripts/go-gate.sh --full` verde; (2) novo dump — às 15:15 `caps.txt` já marcava **195** (+`routine-flows-v1`, +`routine-recovery-v1` sobre o snapshot 193 do doc; `push_wire_attach.go` surgiu em voo) → promover routines flows/recovery a DONE e recountar antes de declarar fechamento; (3) decidir override connectors/whatsapp-connector (smoke em aparelho).

### Rascunho p/ `docs/go-migration-prompt.md` (Progresso)

- Lane `inventory_update` (2026-12-09): `go-parity-inventory.md` re-medido sobre o dump de 193 caps (15:13 -03:00): 155 DONE / 58 PARTIAL / 74 MISSING (287); p9 88/135 (65,2%), p10 130/194 (67,0%). Ondas 3–4 fecharam password managers/1Password/Bitwarden/discord-access/whatsapp-agent+status/workflows media+markers/misc-admin settings/webhooks/remote-chat/quiet-turn/vault-member-save; crm/email e família chat-history ficaram PARTIAL (servidos, não anunciados). Gatesegue vermelho só nos 2 testes `email_wire`; dump derivou p/ 195 minutos depois (+routine-flows/recovery) — re-dump obrigatório no fechamento da onda.

### Riscos / decisões duvidosas

- Árvore em movimento: dump derivou 170→190→193→195 durante a lane; doc congelado no snapshot nomeado (15:13, 193) com caveat no §12. Promover os +2 de routines exige novo dump do orquestrador.
- `whatsapp-agent-connector-v1` DONE: dump o mediu anunciado sob condição de transport live com userData descartável — probe real sem credenciais não foi exercitado nesta lane (só wiring+dump+testes das lanes).
- `context-compact/reset` PARTIAL (não MISSING): rotas `conv_ext` servem honest-409 sem porta ACP viva; pela letra do §3 (handler servido, cap não anunciada) é PARTIAL — se o orquestrador preferir a leitura estrita "honest-400 = MISSING", são −2 PARTIAL/+2 MISSING no misc.
- `connectors-v1`/`whatsapp-connector-v1` mantidos PARTIAL por override antigo (smoke em aparelho), apesar de anunciados+servidos no dump.
- §9 (baseline agrupado) não foi re-auditado linha a linha (nota wave-4 inserida); §6 é a fonte autoritativa.

