---
lane: audit_wave6
status: done
model: muse-ember-1.1-free
session: ses_da3e03ae1ffeYGc9U7dox36SJk
host: pc
updated: 2026-12-09T15:52:00-03:00
---

# audit_wave6 — medição read-only pós ondas 5/6 (2026-12-09 15:47 -03:00)

## Gate executado (2 tentativas, conforme brief)

| Tentativa | Resultado |
|---|---|
| 1ª `./scripts/go-gate.sh --full` | EXIT:1 em `gofmt`: `internal/teamapi/host_tail_final_caps.go` (lane irmã em voo; arquivo formatado segundos depois, mtime 15:45:37) |
| 2ª (única reexecução, após `go build ./...` verde) | EXIT:1 — gofmt clean, `go vet ./...` clean (17s), `go test ./...`: **27 packages ok, só `internal/teamapi` FAIL** |

Falhas do gate (log `/tmp/opencode/audit_wave6_gate.log`):
- `TestFeedbackFinalWithdrawAttachAndRoute` — `feedback-withdraw-v1 not announced (attached [feedback-withdraw-v1])` (attach devolve o nome mas não vira o `Announced` do manifesto; lane `feedback_final` = in_progress).
- `TestFeedbackFinalPhoneAnnouncedWithSender` — idem `phone-feedback-v1`.
- `TestMarkersWireAttachWithDirectSinkAndNilWire` —markers_wire anuncia `[routine-event-markers routine-run-event-markers]` com wire não-pronto + sink; teste quer nenhum (wire vence).

Como o gate morreu no step de teste, o dump do gate **não** foi regenerado. Dump manual equivalente (mesmos passos do script: hostd buildado da árvore compilável, userData/workdir temporários, sem conta) em `/tmp/opencode/audit_wave6_caps.txt` (cópia em `/tmp/opencode/caps.txt`): **228 anunciadas @15:47**. O `caps.txt` prévio (211, 15:34) foi sobrescrito por esta medição. Árvore móvel durante a auditoria (`git diff --stat` mudou de 145→148 inserções entre 15:47–15:48; 107 entradas no status: 5 modificados + 102 untracked) — números são snapshot.

## Números (régua do dono, Bun-proposed — `scripts/go-capability-coverage.py`)

| Métrica | Wave-4 (inventário) | Agora (dump 228) |
|---|---|---|
| Anunciadas sem conta | 193 | **228** (+`sync-v1` com bridge = 229) |
| p9 (135 propostas) | 88 (65,2%), missing 47 | **109 (80,7%), missing 26** |
| p10 (194 propostas) | 130 (67,0%), missing 64 | **155 (79,9%), missing 39** |
| Extras vs p10 (Go à frente do Bun gated-off) | 66 | 76 |

Missing p10 (39): agent-analytics, agent-background-work-v1, agent-error-link-v1, agent-plan-steps-v1, agent-publish-v1, agent-runtime-snapshots, browser-control, browser-secret-vault-v1, browser-vault-skip-v1, channel-picture-v1, context-usage-v1, conversation-delta-item-type-v1, feedback-withdraw-v1, file-request-id-v1, host-analytics, hosted-site-event-markers, media-approval-choice-v1, memory-changes-v1, near-payment-v1, openbot-credits-events-v1, phone-feedback-v1, queue-hold-sign-in-v1, queue-hold-v1, reasoning-efforts-v1, remote-desktop, routine-event-markers, routine-run-event-markers, setting-link-markers-v1, ui-block-auto-answer-v1, ui-block-health-v1, ui-block-location-v1, ui-block-preview-edit-v1, ui-block-vault-v1, video-generation-v1, whatsapp-working-message-v1, workflows-media-account-v1, workflows-media-clips-v1, workflows-media-size-v1, workflows-media-transparent-v1.
Nota de régua: `remote-desktop` conta missing no p10 mas o inventário §7 o exclui (Sunshine/Electron) ⇒ missing server-mode efetivo = 38.

Missing p9 (26): agent-analytics, agent-publish-v1, agent-runtime-snapshots, browser-control, browser-secret-vault-v1, browser-vault-skip-v1, channel-picture-v1, context-usage-v1, feedback-withdraw-v1, host-analytics, hosted-site-event-markers, memory-changes-v1, phone-feedback-v1, reasoning-efforts-v1, remote-desktop, routine-event-markers, routine-run-event-markers, setting-link-markers-v1, ui-block-auto-answer-v1, ui-block-preview-edit-v1, ui-block-vault-v1, video-generation-v1, whatsapp-working-message-v1, workflows-media-account-v1, workflows-media-size-v1, workflows-media-transparent-v1.

## Inventário 287: medido agora vs wave-4

Cruzamento mecânico inventário §6 (status wave-4) × dump 228 (script `/tmp/opencode/audit_wave6_x.py`, saída `/tmp/opencode/audit_wave6_x.txt`):
- **DONE confirmados** (old DONE ∩ anunciado): **155 — zero regressões de anúncio.**
- **Promovidos anunciados**: 23 (11 ex-PARTIAL + 12 ex-MISSING).
- **PARTIAL**: 46 old-PARTIAL não anunciados + 1 ANY (`email-v1`: 6/9 strings) + 3 overrides anunciados-mas-parciais = **50**.
- **MISSING**: **62**. ELECTRON-ONLY: 7. (155+20 promovidos-líquidos+50+62 = 287.)

DONE conservador medido = **175** (155 + 23 − 3 overrides que o inventário segura em PARTIAL mesmo anunciados: `connectors-v1`, `whatsapp-connector-v1` — smoke on-device pendente; `browser-view-v1` — stream producer indisponível). Wave-4 era DONE 155 · PARTIAL 58 · MISSING 74 ⇒ **+20 DONE, −12 PARTIAL, −12 MISSING líquidos**.

Promovidos ex-MISSING→anunciado (12): agent-create-operation-v1, agent-welcome-v1, queue-welcome-v1, routine-flows-v1, routine-recovery-v1, routine-results-v1, workflows-chats-v1, workflows-github-v1, workflows-portable-v1, acp-registry-v1, prompt-detail-v1, prompt-multi-select-v1.
Promovidos ex-PARTIAL→anunciado (11): agent-import-v1, agent-turn-retry-v1, chat-history-v1, message-client-id-v1, context-compact-v1, context-reset-v1, connectors-v1*, whatsapp-connector-v1*, browser-view-v1*, hermes-import-v1, agent-usage-limit-v1. (*override PARTIAL)
Ressalva: `chat-history/context-compact/context-reset` têm produtor de sessão fiado (`turns.ContextSessionWiring`, daemon.go:511 no diff) mas sessão ACP longa viva não foi provada em smoke — DONE provisório frágil.

### Por área (DONEconf = confirmado; PROM = promovido anunciado; P/M = ainda partial/missing)

| Área | Tot | DONEconf | PROM | ANY | PARTIAL | MISSING | ELECTRON |
|---|---|---|---|---|---|---|---|
| agents | 26 | 15 | 4 | 0 | 4 | 3 | 0 |
| memories | 7 | 5 | 0 | 0 | 1 | 1 | 0 |
| instructions | 1 | 1 | 0 | 0 | 0 | 0 | 0 |
| folders & library | 5 | 3 | 0 | 0 | 0 | 2 | 0 |
| sidebar & dashboard | 2 | 2 | 0 | 0 | 0 | 0 | 0 |
| pins & sidebar | 1 | 1 | 0 | 0 | 0 | 0 | 0 |
| conversations & messages | 8 | 5 | 2 | 0 | 0 | 1 | 0 |
| channels | 9 | 8 | 0 | 0 | 0 | 1 | 0 |
| threads | 10 | 9 | 0 | 0 | 0 | 1 | 0 |
| tasks & queue | 10 | 8 | 1 | 0 | 0 | 1 | 0 |
| routines | 12 | 6 | 3 | 0 | 0 | 3 | 0 |
| admin/host | 24 | 10 | 0 | 0 | 5 | 9 | 0 |
| storage | 4 | 3 | 0 | 0 | 0 | 1 | 0 |
| files & attachments | 8 | 5 | 0 | 0 | 3 | 0 | 0 |
| vault | 3 | 3 | 0 | 0 | 0 | 0 | 0 |
| providers | 30 | 2 | 0 | 0 | 22 | 6 | 0 |
| mcp | 4 | 1 | 0 | 0 | 3 | 0 | 0 |
| skills | 6 | 6 | 0 | 0 | 0 | 0 | 0 |
| connectors | 11 | 8 | 2* | 0 | 0 | 1 | 0 |
| workflows | 22 | 8 | 3 | 0 | 0 | 11 | 0 |
| crm/email | 3 | 0 | 0 | 1 | 2 | 0 | 0 |
| usage/credits | 9 | 6 | 1 | 0 | 0 | 2 | 0 |
| push | 8 | 5 | 0 | 0 | 0 | 3 | 0 |
| voice | 5 | 3 | 0 | 0 | 2 | 0 | 0 |
| browser | 16 | 9 | 1* | 0 | 1 | 1 | 4 |
| remote-screen | 1 | 1 | 0 | 0 | 0 | 0 | 0 |
| misc (turns/context/webhooks) | 49 | 22 | 6 | 0 | 3 | 15 | 3 |

Overrides PARTIAL mantidos pelo inventário mesmo anunciados: connectors-v1, whatsapp-connector-v1 (connectors PROM=2*) e browser-view-v1 (browser PROM=1*) — por isso o DONE conservador desconta 3.

## Furos

### Announced-sem-handler / sem-produtor
- Mecanismo são: `Router.Capabilities()` (`teamapi.go:386+`) só lista cap se **todas** as rotas declaradas têm handler não-nil; `Validate()` é o guard. Dump=228 ⇒ nenhuma anunciada com rota declarada órfã. Caps sem rotas declaradas (event/marker-only) passam trivialmente — é aí que mora o risco.
- Furo concreto em voo: `markers_wire` anuncia `routine-event-markers`/`routine-run-event-markers` com wire não-pronto (teste vermelho acima). Hoje o daemon **não** chama `WithMarkersWire` (grep vazio em daemon/) ⇒ dump honesto; fiar como está anuncia sem produtor. Corrigir antes de fiar.
- `feedback_final`: attach devolve nome sem virar `Announced`; daemon nunca chama `WithFeedbackFinalCapabilities` (grep vazio) ⇒ withdraw/phone fora do dump (honesto), testes vermelhos (lane em voo).
- Promovidos têm attach logado no dump (`/tmp/opencode/audit_wave6_dump.err`: routines rest, workflow producers, acp registry, prompts final, agent create, queue lifecycle final) — handler existe; qualidade honesto-vazia vs produtor real não foi auditada linha a linha.

### Rotas duplicadas / attaches sobrepostos
- Lookup é **first-match** sobre slice (`teamapi.go:243-249`): segunda registration do mesmo método+path é morta (não quebra; `Validate` dos testes do daemon passou no gate).
- Attach duplicado no log do dump: `chat-history-v1` (convExt daemon.go:526 + chatHistory :536 — literais de rota disjuntos no grep, anúncio sobreposto), `agent-welcome-v1`/`queue-welcome-v1` (agent-create + queue-lifecycle-final), `installed-skills` (skills-tail + feedback/memories), `agent-usage-limit-v1` (`[]` no attach antigo, anunciado depois pelo agent-admin-final). Nenhuma duplicação por path provada; dedup recomendado antes do commit da wave.
- Attaches chamados que anunciam `[]` (honestos): media-tail, context-prompts (substituído pelo prompts-final), agent-tail, announce-audit, agent-usage-limit (1º), host-appearance, host-signal-home.

### Produtores ausentes (clusters dos 62 MISSING / 50 PARTIAL)
1. **Workflows media** (11 MISSING): sem media generator/registry — só `workflows-media-v1` (keep-picture) anuncia.
2. **Providers/MCP gated** (22P+6M providers; 3P mcp): lock opencode-only; `mcp_producers` in_progress — decisão do orquestrador pendente.
3. **Host destrutivo/lifecycle** (admin/host 9M): restart/update/release/owner-transfer/safe-mode/audit/member-update + hosted-sites (CentralAuth sem método de sites).
4. **Misc produtor** (15M): custom-agents/model-visibility(+kept)/model-steering/near-wallet/near-payment (seams ausentes), ui-block facets ×5 (UiBlockFinalWiring pronto, Attach não chamado no daemon — grep vazio; linhas do coordenador no relatório `uiblock_final.md`), reasoning-efforts (flag projector), setting-link-markers, video-generation, phone-feedback (sem sender), acp-registry já promovido.
5. **Chat/context** (5M): conversation-delta writer, channel-picture REF, context-usage (ACP não reporta), memory-changes writer, agent event feeds (background-work/error-link/plan-steps/runtime-snapshots/analytics schema), reasoning-efforts.
6. **Push live-activity** (3M): store+rotas prontos, `WithLiveActivityCapabilities` nunca chamado.
7. **Browser tail**: browser-vault-skip (sem takeover producer); browser-secret-vault: bridge fiado mas `Available()=false` p/ headless producer (daemon.go:1030 comentário) ⇒ não anuncia por design.
8. **WhatsApp working-message**: producer whatsmeow existe (lane done) mas attach não chamado — anúncio condicionado à fiação ingress+attach em batch (relatório da lane).
9. **Routines resto**: routine-flow-stop (Stopper), routine-results-whatsapp, routine-run-command.

## Verificações frescas (item 4 do brief)
- `gofmt -l ./cmd ./internal`: **vazio** (15:48).
- `go vet ./...`: **sem saída** (limpo; idem no gate).
- `git status --short`: **107 entradas** (5 M: daemon/admin.go, daemon/daemon.go, daemon/events.go, teamapi/pending_inputs.go, turns/turns.go; 102 untracked — ondas 5/6 inteiras não commitadas). Diff: 5 files, 148+/54− (mudando durante a auditoria).
- Packages no gate: 27 ok; único FAIL = teamapi (3 testes acima). Dump manual EXIT:0.

## Próximos alvos (ordem sugerida)
1. **Zerar o vermelho do teamapi** (feedback_final flip `Announced`; markers_wire wire-wins) e rodar gate completo verde — só então promover DONE no inventário e commitar a wave (107 arquivos soltos).
2. **Fiar producers prontos não-chamados** (linhas do coordenador nos relatórios das lanes): `WithFeedbackFinalCapabilities`, `WithMarkersWire` (pós-fix), `UiBlockFinalWiring.Attach`, whatsapp-working (ingress+attach), live-activity, workflow-presence hook, channel-picture REF dispatch.
3. **Dedup de attaches** (chat-history/welcome/installed-skills) antes do commit.
4. **Producers inexistentes** (não é fiação): media generator/registry, ACP usage report, delta-item writer, CentralAuth sites, NEAR wallet/payment, feedback sender, memory-outcome writer, queue-hold producer.
5. **Decisão do dono**: host destrutivo (9) + provider surfaces reais vs gated opencode-only (28 PARTIAL/MISSING providers+mcp).
6. **Smoke on-device** p/ sair dos overrides: connectors/WhatsApp transport, browser-view stream, chat/context com sessão ACP longa viva.

## Rascunho p/ `docs/go-migration-prompt.md` (Progresso)
> 2026-12-09 (wave-6 audit, dump 228): anunciadas 228 (p9 109/135=80,7% missing 26; p10 155/194=79,9% missing 39; extras 76). Inventário 287 medido: DONE 175 conservador (155 confirmados + 23 promovidos − 3 overrides) · PARTIAL 50 · MISSING 62 · ELECTRON 7 — zero regressões vs wave-4 (155/58/74). Gate vermelho só em teamapi: 3 testes (feedback_final ×2, markers_wire ×1; lanes em voo). Árvore com 107 arquivos não commitados (ondas 5/6). Próximo: gate verde + fiar UiBlockFinal/feedback/markers/live-activity/whatsapp-working; produtores ausentes concentrados em workflows-media, providers gated, host destrutivo (decisão do dono).