---
lane: owner_blockers
status: done
model: Muse Ember 1.1 Free (muse-ember-1.1-free)
session: ses_da3cfed9dffeRUkzhWYigi5cRO
host: pc
updated: 2026-12-09T16:10:00-03:00
---

# owner_blockers — lista do dono (docs-only, sem commit)

Base medida: `docs/lanes/gate_verify.md` — gate `--full` verde, dump **253**
(+1 bridge-only), **p9 121/135 (89,6%, missing 14)**, **p10 174/194 (89,7%,
missing 20)**. Inventário: `docs/go-parity-inventory.md` §4/§6/§7/§10/§12;
agrupamento conferido em `docs/lanes/handoff_final.md`.

Regra aplicada: sem produtor real + rota + teste, **não anunciar** capability.
"Depende do dono" abaixo = credencial/conta/decisão de escopo/vendor; onde o
bloqueio é só engenharia, está escrito "sem credencial sua".

## (a) Produtor inexistente no host — 19 dos 20 (server-mode)

| Item (capability) | Bloqueio (evidência) | Ação/decisão do dono | Impacto |
|---|---|---|---|
| `browser-secret-vault-v1` | Sem pending-secret registry (§10.8); rota declarada PARTIAL, não anunciada. Não é Electron-only: Bun headless passa `vault` (§7) | Autorizar produtor pending-secret (registry + prompt de segredo) no browser headless, ou manter fora | +1 p10 |
| `browser-vault-skip-v1` | Projeção pronta, sem produtor de takeover (`vault_skip_browsing.go:65-74`, §10.8) | Decidir se takeover manual do browser entra no server-mode; se sim, autorizar fonte de takeover | +1 p10 |
| `near-payment-v1` | Sem wallet/payment NEAR (§6 L5, §10.9) | Fornecer wallet/serviço NEAR + credenciais, ou recusar formalmente | +1 p10 |
| `hosted-site-event-markers` | CentralAuth sem método/produtor de sites (§10.9; irmão `hosted-sites-v1` idem, §10.2) | Expor método autorizado de sites no CentralAuth + conta signed-in, ou recusar | +1 p10 |
| `video-generation-v1` + `workflows-media-account-v1` + `workflows-media-clips-v1` + `workflows-media-size-v1` + `workflows-media-transparent-v1` | Sem media generator/registry; seams `wf_media` nil, só keep-picture anuncia (§10.1) | Escolher vendor/generator de mídia/vídeo + credenciais/preço/conta, ou manter gated | +5 p10 |
| `agent-publish-v1` | Seam `Publisher` do marketplace ausente (§6 PARTIAL, §10.3) | Conta marketplace signed-in + autorizar implementar `Publisher`, ou manter PARTIAL | +1 p10 |
| `queue-hold-sign-in-v1` | ACP não expõe sinal de auth; irmão `queue-hold-v1` DONE (§6 nota pós-249) | Sem credencial sua: exigir sinal de auth no provider/ACP upstream, ou aceitar só o irmão | +1 string p10 |
| `context-usage-v1` | ACP não reporta token usage (§6 L5, §10.4) | Provider que reporte usage, ou autorizar metering local como fonte — nunca fabricar | +1 p10 |
| `openbot-credits-events-v1` | Sem accounting de créditos ACP (§6 L5) | Fonte de accounting (provider/conta) ou recusar | +1 p10 |
| `phone-feedback-v1` | Sem sender de phone feedback (§10.9); rota `/v1/agent-approvals/send-phone-feedback` | Fornecer destino/sender de push-phone + credencial, ou recusar | +1 p10 |
| `agent-analytics`, `host-analytics` | Schema v15 não satisfeito nas condições do dump (§4, §10.8) | Sem credencial sua: autorizar lane schema v15 + produtores de eventos; anunciar só com dump verde | +2 p10 |
| `agent-error-link-v1` | `ErrorLinkSource` nunca injetado; fonte Bun é Codex-only (`accounts.google.com`), host é opencode-only (§10.8) | Decidir: manter Codex-only fora do opencode ou trocar harness/provider | +1 p10 |
| `conversation-delta-item-type-v1` | Emitter pronto; falta fonte de streaming de turns (Lote C) com messageId/createdAt/itemType/revision (§10.4) | Sem credencial sua: autorizar/priorizar fiação Lote C (orquestrador) | +1 p10 |
| `setting-link-markers-v1` | Marcador producer-blocked (§10.9) | Autorizar fonte/produtor de marcadores de settings, ou manter fora | +1 p10 |

Subtotal (a): **19 capabilities** → p10 literal 174 → 193/194 se todas fecharem.

## (b) ELECTRON-ONLY — 1 dos 20

| Item | Bloqueio | Ação/decisão | Impacto |
|---|---|---|---|
| `remote-desktop` | Sunshine (captura KMS/X11/Wayland) do app desktop; Bun headless nunca passa `remoteScreen` (§7 baseline, §9) | Nenhuma no server-mode. Só muda se o dono redefinir escopo p/ paridade desktop | 0 server-mode; é o teto 193/194 da régua literal |

## (c) Decisões do dono — **fora** dos 20 da régua p10

Nenhum dos 20 é, literalmente, decisão do dono (`handoff_final.md`). Estas
decisões travam o denominador 287 / PARTIALs, mas **não** movem p10:

| Bloco | Bloqueio | Decisão do dono | Impacto |
|---|---|---|---|
| Host destrutivo/lifecycle (§10.2) | `host-restart-v1`, `host-update-v1` (+early-access), `host-release-v1`, `owner-transfer-v1`, `host-member-update-v1`, `server-audit-v1`, `server-safe-mode-v1` MISSING; `instance-transfer-*`/`host-key-rotation-v1` PARTIAL (apply/rotate aguarda) | Autorizar cada ação destrutiva (+janela de manutenção) ou manter gated. `hosted-sites-v1` aqui é produtor, não decisão (ver (a)) | 0 p10 (Bun gated-off); fecha MISSING do 287 |
| Live-voice (§12) | `live-voice-v1`/`live-voice-account-v1` PARTIAL honest-400 = paridade Bun flag-off; produtor owner-declined (sem entitlement Codex realtime, decisão `84d22ff`) | Reverter decisão + obter entitlement/credencial realtime, ou manter declined | 0 p10; 2 PARTIAL do 287 |
| Providers reais vs gated (§10.3, §12) | 2 DONE · 22 PARTIAL · 6 MISSING sob lock opencode-only; `providers-v2..v8` (§8) MISSING; Bun gated-off | Ruling: manter shapes gated honestos opencode-only (1º passo L4) **ou** implementar contas reais + credenciais por provider | 0 p10; maior bloco do 287 |

## Checklist curto para o dono

1. **Credenciais/contas:** wallet NEAR, CentralAuth sites, generator de mídia/vídeo, marketplace signed-in, sender phone-feedback — sem isso, (a) fica honesto-fora.
2. **Escopo:** takeover de browser, Codex-only do `agent-error-link-v1`, metering local vs provider p/ usage/credits.
3. **Decisões (c):** destrutivo/lifecycle, live-voice (reverter?), providers reais ou gated.
4. **Sem você:** analytics v15, conversation-delta Lote C, setting-link — é priorizar lane do orquestrador + gate verde.

## Verificação / limites

- Docs-only: nenhum build/teste Go rodado; nenhum arquivo de código tocado; sem commit.
- Snapshot é o do `gate_verify` (dump 253 sobre árvore com WIP paralelo):
  lanes irmãs em árvore (`analytics_schema`, `conversation_delta`,
  `context_usage_producer`, `media_gateway`, `setting_link_marker`) podem
  mudar estes 20 — re-rodar o gate `--full` antes de promover qualquer número.
- Linhas do coordenador: nenhuma de código nesta lane.
