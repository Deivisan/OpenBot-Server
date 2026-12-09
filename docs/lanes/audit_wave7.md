---
lane: audit_wave7
status: done
model: muse-ember-1.1-free
session: ses_da3dcae18ffeRX1YcM1wdfkvIt
host: pc
updated: 2026-12-09T18:55:15Z
---

# audit_wave7 — medição read-only pós ondas 6/7 (2026-12-09 15:52 -03:00)

## Gate executado (2 tentativas, conforme brief)

| Tentativa | Resultado |
|---|---|
| 1ª `./scripts/go-gate.sh --full` | EXIT:1 em `gofmt`: `internal/teamapi/channel_image_apply_attach.go` + `channel_image_apply_picture.go` (lane `channel_image_apply` em voo, mtimes 15:49:11–15:49:21; test file mudou durante leitura do gofmt) |
| 2ª (única reexecução, após `go build ./...` verde + gofmt limpo em ~50s de polls) | EXIT:1 — gofmt clean, `go vet ./...` clean (5s), `go test ./...`: **28 packages ok, FAIL em 2**: `internal/routines` (3 testes) + `internal/teamapi` (1 teste) |

Falhas do gate (log `/tmp/opencode/audit_wave7_gate.log`):
- `TestMarkersWireSaveDeleteStamps` — sink calls = 6, want 3 (stamps duplicados).
- `TestMarkersWireFinishRunStamps` — sink calls = 5, want 4.
- `TestMarkersWireOnceStamps` — sink calls = 4, want 2 (2× exato nos outros dois: markers_wire + markers_final carimbando o mesmo evento).
- `TestMarketplaceAccountWiringAttachSignedIn` — `agent-publish-v1 not announced with signed-in account: [agent-import-v1 agent-import-v2 agent-install-v1 hermes-import-v1 agent-update-v1]` (lane `marketplace_account` in_progress desde 15:48; seam Publisher ausente no attach atual).

Como o gate morreu no step de teste, o dump do gate **não** foi regenerado. 1ª tentativa de dump manual descartada (build vermelho por redeclaração `containsString`/`truncateUTF16` de `mcp_signin_oauth.go` em voo; binário velho de 211 = wave5). Após polls até build verde (18:52:16Z), dump manual equivalente (mesmos passos do script: hostd da árvore compilável, userData/workdir temporários, sem conta): **243 anunciadas @ 18:52:18Z** (`/tmp/opencode/audit_wave7_caps.txt`, cópia em `/tmp/opencode/caps.txt`; attach log em `/tmp/opencode/audit_wave7_dump.err`). Snapshot estável no dump (git status/diff idênticos antes/depois: 160 entradas, 17 files 356+/92−) — mas a árvore segue se movendo (173 entradas às 18:55:15Z): números são snapshot carimbado.

## Números (régua do dono, Bun-proposed — `scripts/go-capability-coverage.py`)

| Métrica | Wave-4 (inventário) | Wave-6 (dump 228) | Agora (dump 243) |
|---|---|---|---|
| Anunciadas sem conta | 193 | 228 | **243** (+`sync-v1` com bridge = 244) |
| p9 (135 propostas) | 88 (65,2%), missing 47 | 109 (80,7%), missing 26 | **117 (86,7%), missing 18** |
| p10 (194 propostas) | 130 (67,0%), missing 64 | 155 (79,9%), missing 39 | **166 (85,6%), missing 28** |
| Extras vs p10 (Go à frente do Bun gated-off) | 66 | 76 | 80 |

Missing p10 (28): agent-analytics, agent-background-work-v1, agent-error-link-v1, agent-plan-steps-v1, agent-publish-v1, agent-runtime-snapshots, browser-secret-vault-v1, browser-vault-skip-v1, channel-picture-v1, context-usage-v1, conversation-delta-item-type-v1, file-request-id-v1, host-analytics, hosted-site-event-markers, memory-changes-v1, near-payment-v1, openbot-credits-events-v1, phone-feedback-v1, queue-hold-sign-in-v1, queue-hold-v1, reasoning-efforts-v1, remote-desktop, setting-link-markers-v1, video-generation-v1, workflows-media-account-v1, workflows-media-clips-v1, workflows-media-size-v1, workflows-media-transparent-v1.
Missing p9 (18): agent-analytics, agent-publish-v1, agent-runtime-snapshots, browser-secret-vault-v1, browser-vault-skip-v1, channel-picture-v1, context-usage-v1, host-analytics, hosted-site-event-markers, memory-changes-v1, phone-feedback-v1, reasoning-efforts-v1, remote-desktop, setting-link-markers-v1, video-generation-v1, workflows-media-account-v1, workflows-media-size-v1, workflows-media-transparent-v1.
Nota de régua: `remote-desktop` conta missing nas duas, mas o inventário §7 o exclui (Sunshine/Electron) ⇒ missing server-mode efetivo: **p9 = 17, p10 = 27**.
Caps novas vs wave-6 (15, nenhuma perdida — `caps7 ⊇ caps6`): browser-control, email-files-v1, email-suggest-v1, feedback-withdraw-v1, mcp-access-v1, mcp-servers-v1, media-approval-choice-v1, routine-event-markers, routine-run-event-markers, ui-block-auto-answer-v1, ui-block-health-v1, ui-block-location-v1, ui-block-preview-edit-v1, ui-block-vault-v1, whatsapp-working-message-v1.

## Inventário 287: medido agora vs wave-4/wave-6

Cruzamento mecânico inventário §6 (status wave-4) × dump 243 (script `/tmp/opencode/audit_wave7_x.py`, saída `/tmp/opencode/audit_wave7_x.txt`):
- **DONE confirmados** (old DONE ∩ anunciado): **155 — zero regressões** (idem wave-6).
- **PARTIAL medido: 47** (46 não-anunciados/servidos-parciais + 1 ANY `email-v1` com 8/9 strings; core `email-v1` segue não-anunciada).
- **MISSING: 56**. ELECTRON-ONLY: 7. (184+47+56 = 287.)

DONE conservador medido = **184** (155 + 29 promovidos líquidos − 0; overrides `connectors-v1`/`whatsapp-connector-v1`/`browser-view-v1` anunciados mas segurados em PARTIAL pelo inventário — smoke on-device pendente, sem evidência nova na árvore). Wave-4 era 155/58/74, wave-6 era 175/50/62 ⇒ **vs wave-6: +9 DONE, −3 PARTIAL, −6 MISSING**.

Promovidos desde a wave-6 (9): ex-MISSING→DONE (6): `whatsapp-working-message-v1`, `ui-block-{auto-answer,health,location,preview-edit,vault}-v1`. ex-PARTIAL→DONE (3): `mcp-access-v1`, `feedback-withdraw-v1`, `media-approval-choice-v1`. Fora do 287: `email-v1` progrediu 6/9→8/9 strings (ANY, segue PARTIAL); §8 `provider-many-accounts-v2` e marcadores `opencode`/`local-providers*`/`open-providers-v1` anunciados via `WithProviderMarkers` (gated-on-absent-accounts, por design — §8 MISSING→anunciado); `agent-import-v2` anunciado (já na wave-6).

### Por área (DONE/PARTIAL/MISSING medidos agora; wave-4 entre parênteses no texto)

| Área | Tot | DONE | ANY | PARTIAL | MISSING | ELECTRON |
|---|---|---|---|---|---|---|
| agents | 26 | 19 | 0 | 4 | 3 | 0 |
| memories | 7 | 5 | 0 | 1 | 1 | 0 |
| instructions | 1 | 1 | 0 | 0 | 0 | 0 |
| folders & library | 5 | 3 | 0 | 0 | 2 | 0 |
| sidebar & dashboard | 2 | 2 | 0 | 0 | 0 | 0 |
| pins & sidebar | 1 | 1 | 0 | 0 | 0 | 0 |
| conversations & messages | 8 | 7 | 0 | 0 | 1 | 0 |
| channels | 9 | 8 | 0 | 0 | 1 | 0 |
| threads | 10 | 9 | 0 | 0 | 1 | 0 |
| tasks & queue | 10 | 9 | 0 | 0 | 1 | 0 |
| routines | 12 | 9 | 0 | 0 | 3 | 0 |
| admin/host | 24 | 10 | 0 | 5 | 9 | 0 |
| storage | 4 | 3 | 0 | 0 | 1 | 0 |
| files & attachments | 8 | 5 | 0 | 3 | 0 | 0 |
| vault | 3 | 3 | 0 | 0 | 0 | 0 |
| providers | 30 | 2 | 0 | 22 | 6 | 0 |
| mcp | 4 | 2 | 0 | 2 | 0 | 0 |
| skills | 6 | 6 | 0 | 0 | 0 | 0 |
| connectors | 11 | 9 | 0 | 2* | 0 | 0 |
| workflows | 22 | 11 | 0 | 0 | 11 | 0 |
| crm/email | 3 | 0 | 1 | 2 | 0 | 0 |
| usage/credits | 9 | 7 | 0 | 0 | 2 | 0 |
| push | 8 | 5 | 0 | 0 | 3 | 0 |
| voice | 5 | 3 | 0 | 2 | 0 | 0 |
| browser | 16 | 9 | 0 | 2* | 1 | 4 |
| remote-screen | 1 | 1 | 0 | 0 | 0 | 0 |
| misc (turns/context/webhooks) | 49 | 35 | 0 | 1 | 10 | 3 |
| **Total denominador** | **287** | **184** | (1) | **47** | **56** | (7 excl.) |

\* Overrides anunciados-mas-PARTIAL: connectors (2) e browser-view (1, dentro dos PARTIAL 2 do browser).

## Furos

### Announced-sem-handler / sem-produtor
- Mecanismo são: `Router.Capabilities()` (`teamapi.go:386-408`) só lista cap se `Announced` **e** toda rota declarada resolve handler não-nil; `Validate()` (`teamapi.go:365`) é o guard de startup. Dump=243 ⇒ nenhuma anunciada com rota declarada órfã. Caps sem rotas declaradas (event/marker-only) passam trivialmente — risco concentrado aí (abaixo).
- **Furo concreto (produtor duplicado, não ausente)**: `routine-event-markers`/`routine-run-event-markers` anunciados com `WithMarkersWire` fiado (`daemon.go:908`, `AttachStore`+`AttachScheduler`), mas os 3 testes vermelhos mostram cada evento carimbado **2×** (markers_wire + `markersFinalStamp*` do emitter final nos mesmos paths `Save/Delete/FinishRun`). Wave-6 temia anunciar sem produtor; hoje anuncia com produtor dobrado — clientes recebem evento duplicado. Corrigir a fonte única antes do commit.
- Facetas ui-block ×5 anunciadas com attach real (`UiBlockFinalWiring{Driver: turns, Store: sqlStore, VaultProvider}` + `Attach(router, mcpBridge)`, `daemon.go:689-702`) — binding resolvido na lane `uiblock_final` (done). Comentário stale em `daemon.go:685-688` diz o contrário ("facets stay unannounced").
- `whatsapp-working-message-v1` anunciado com producer whatsmeow (`WhatsAppWorkingProducer()` do engine, `daemon.go:973`); comentário stale em `daemon.go:969` ("still has no status-post producer") contradiz o attach 4 linhas abaixo. Smoke on-device pendente (família connectors).
- `mcp-access-v1`/`mcp-servers-v1` via `WithMCPWire{UserData, Roles}` (`daemon.go:833`) com producers reais (`mcp_producers_impl.go`, store em userData) — != gated-400 anterior; sign-in pair segue PARTIAL gated.
- `browser-control` anunciado (`WithBrowserControlCapabilities`, `daemon.go:885`); qualidade honesto-vazia (HeadlessBrowserHost parity) não auditada linha a linha nesta lane.
- `agent-publish-v1` segue missing no dump (sem conta E sem seam Publisher): o teste vermelho da lane `marketplace_account` espera anúncio signed-in — produtor ausente hoje, não só fiação.
- `email-v1` (string core) não anunciada apesar de 8/9 side-strings ⇒ módulo ANY/PARTIAL; `crm-v1`/`email-drafts-v1` idem.

### Rotas duplicadas / attaches sobrepostos (log do dump 243)
- Lookup é **first-match** sobre slice: segunda registration do mesmo método+path é morta (não quebra; `Validate` passou). Duplicações de anúncio no log: `chat-history-v1` (convExt + chatHistory), `media-approval-choice-v1` (feedbackFinal + webhookMisc), `agent-welcome-v1`/`queue-welcome-v1` (agentCreate + queueLifecycleFinal), `installed-skills` (skillsTail + feedback/memories), `agent-usage-limit-v1` (`[]` no attach antigo, anunciado depois pelo agent-admin-final). Nenhuma duplicação por path provada; dedup recomendado antes do commit da wave.
- Attaches que anunciam `[]` (honestos): media-tail, context-prompts, agent-tail, announce-audit, agent-usage-limit (1º), host-appearance, host-signal-home; `workflow finished push attached: workflows=false live=false`.

### Produtores ausentes (clusters dos 56 MISSING / 47 PARTIAL)
1. **Workflows media** (11 MISSING): sem media generator/registry; só `workflows-media-v1` anuncia.
2. **Providers/MCP gated** (22P+6M providers; 2P mcp sign-in): lock opencode-only; marcadores anunciam gated-on-absent por design.
3. **Host destrutivo/lifecycle** (admin/host 9M): restart/update/release/owner-transfer/safe-mode/audit/member-update + hosted-sites (CentralAuth sem método de sites) — decisão do dono.
4. **Misc produtor** (10M): custom-agents/model-visibility(+kept)/model-steering/near-wallet/near-payment (seams ausentes), phone-feedback (sem sender), reasoning-efforts (flag projector), setting-link-markers, video-generation.
5. **Chat/context** (6M): conversation-delta writer, channel-picture REF (attach `WithChannelImageApply` pronto na lane em voo; daemon nunca chama), context-usage (ACP não reporta), memory-changes writer, agent event feeds (background-work/error-link/plan-steps/analytics schema).
6. **Push live-activity** (3M): store fiado no workflow-finished mas `live=false` no dump ⇒ não anuncia.
7. **Browser tail**: browser-vault-skip (sem takeover producer); browser-secret-vault PARTIAL (sem pending-secret registry).
8. **Routines resto**: routine-flow-stop (Stopper), routine-results-whatsapp, routine-run-command.
9. **Folders/storage tail**: agent-folders/channel-folders, storage-workflow-files, agent-thread-requests, queue-hold (sem provider-restart producer).

## Verificações frescas (item 4 do brief)
- Gate (2ª): `gofmt` clean · `go vet ./...` clean (5s) · testes 28 ok / 2 FAIL (acima).
- `gofmt -l ./cmd ./internal` fresco 18:55:15Z: **`internal/webrtc/frames.go`** (lane irmã editando neste instante — árvore móvel).
- `go vet ./...` fresco: vermelho inicial `agents_changed_fix.go:96 undefined: teamapi` (lane irmã), **verde no poll 4 (18:55:05Z)** após fix da lane.
- `git status --short` 18:55:15Z: **173 entradas** (21 M + 152 ??); diff 21 files, 414+/137−. Ondas 6/7 inteiras não commitadas (HEAD `943ae44` = wave5).

## Próximos alvos (ordem sugerida)
1. **Zerar o vermelho** (rotina de markers: fonte única de stamp wire-vs-final; `marketplace_account`: seam Publisher p/ `agent-publish-v1` signed-in) → gate `--full` verde com dump → só então promover DONE no inventário e commitar a wave (173 arquivos soltos).
2. **Fiar producers prontos não-chamados**: `WithChannelImageApply` (channel-picture + file-request-id, lane em voo), live-activity (`live=false` → true), workflow-presence hook, routine-flow-stop Stopper.
3. **Dedup de attaches** (chat-history, media-approval-choice, welcome/queue-welcome, installed-skills, usage-limit duplo) antes do commit; scrub dos comentários stale (`daemon.go:685-688` ui-block, `:969` whatsapp, `:906-907` markers).
4. **Producers inexistentes** (não é fiação): media generator/registry, ACP usage, delta writer, memory-outcome writer, CentralAuth sites, NEAR wallet/payment, feedback sender, queue-hold producer, folders agent/channel.
5. **Decisão do dono**: host destrutivo (9M admin) + provider surfaces reais vs gated opencode-only (28 P/M).
6. **Smoke on-device** p/ sair dos overrides: connectors/WhatsApp transport+working-message, browser-view stream, chat/context sessão ACP longa.

## Rascunho p/ `docs/go-migration-prompt.md` (Progresso)
> 2026-12-09 (wave-7 audit, dump 243): anunciadas 243 sem conta (244 com bridge `sync-v1`: p9 117/135=86,7% missing 18 [17 server-mode]; p10 166/194=85,6% missing 28 [27 server-mode]; extras 80). Inventário 287 medido: DONE 184 · PARTIAL 47 · MISSING 56 · ELECTRON 7 — zero regressões vs wave-6 (175/50/62) e wave-4 (155/58/74); +9 DONE desde a wave-6 (ui-block facets ×5, whatsapp-working, mcp-access, feedback-withdraw, media-approval-choice). Gate vermelho só em 2 packages: routines markers (stamps 2×, 3 testes) + teamapi marketplace_account (agent-publish sem Publisher, lane em voo). Árvore com 173 arquivos não commitados (ondas 6/7). Próximo: gate verde (fonte única de markers + Publisher), fiar channel-picture/live-activity, dedup de attaches; produtores ausentes concentrados em workflows-media (11M), host destrutivo (9M, decisão do dono) e providers gated (28 P/M).
