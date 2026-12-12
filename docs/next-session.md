# Handoff — próxima sessão (host Go / app OpenBot)

**Leia primeiro este arquivo.** Detalhe dos bugs: [`bugs-current.md`](bugs-current.md).
Histórico da sessão: [`debug-session-2026-12-09.md`](debug-session-2026-12-09.md).

## Update (2026-12-12)

- **Go host 0.3 released and deployed.** Tag `v0.3-go` on `6c05cea`;
  GitHub Actions run `49011352198` (test + race on changed packages +
  dump/ruler + arm64/amd64) green; release assets
  `openbot-go-hostd-v0.3-linux-{arm64,amd64}` + sha256. Arm64 binary:
  32,571,554 B, statically linked, `--version` = `0.3`, sha256
  `17944f039ce6…`. Live host restarted on it: `version=0.3`,
  `host_impl=go`, 266 signed-in capabilities, `google-apps-usage-v1`
  announced, Signal ready. Backup at
  `/usr/local/bin/openbot-go-hostd.bak-v0.3-20261212155357`.
- **Version plumbing:** `go/VERSION` = `0.3`, stamped with
  `-ldflags "-X main.version=…"` by CI and `scripts/go-phone-build.sh`;
  `OPENBOT_HEADLESS_VERSION` still overrides at runtime. The release job
  asserts `tag == v$(cat go/VERSION)-go`.

- **Gate hardening (after a four-reviewer audit).** The coverage step now
  fails closed (`--min-p9 124 --min-p10 179 --expect-p9-total 135
  --expect-p10-total 196`); `--dump-capabilities` calls `Router.Validate()`
  so an announced capability without a handler exits non-zero instead of
  vanishing; the daemon proof test asserts 257 unsigned / 266 signed-in;
  `go-gate.sh --full` builds linux/arm64; CI runs `go test -race` and the
  same dump+ruler. `scripts/check-host-sync.sh` now measures the overlay
  from the merged release parent (not `upstream/main`, which diverged from
  the v0.88 tag) and lists the two known browser patches
  (`src/backend/browser-cdp.ts`, `src/backend/browser-host.ts`) plus their
  changelog; any new edited upstream file still fails.
- **Known audit gaps (follow-up, not blocking 0.3):** the pinned extras
  audit has 68 rows while the dump announces 81 (13 unaudited); the Go
  router has no contract-derived route guard (only `Validate` over the
  hand-typed refs); `check-host-sync.sh` does not fetch tags or accept a
  pin in CI yet; and the full `-race` suite still trips on pre-existing
  fixture races in `internal/connectors` (CI races only the packages this
  release changes: acp, turns, teamapi, account, daemon).
- **Quiet answers (F1/F2 fixed, `finalTextTracker`).** A repeated
  `tool_call_update` for the same `toolCallId` no longer splits the answer,
  and a turn that ends inside its first tool call reports nothing instead
  of persisting narration. Tests: repeated-update, narration-only (no
  assistant row), trailing-tool answer.

- **v0.88 promoted.** The fork `headless-server-mode-0850` was
  fast-forwarded to `5bf596b5ad` (upstream v0.88.0, 162 commits, zero
  conflicts) and pushed; the product pin/docs now point there. Bun
  quality gates were already green at the candidate.
- **`google-apps-usage-v1` ported to Go** (`WithGoogleAppsUsage`): the
  same preference file as Bun (`openbot-google-apps-usage-v1.json`),
  `limitCredits` update, and paid credits read through CentralAuth
  (`GET /v1/google-apps/credits`, host headers — `account.Client.GoogleAppsPaidCredits`).
  The host performs no Google app calls, so call counters stay at the file
  value (zero) and `stopped` is null. On the device the capability is
  announced (`/v1/debug/capabilities`) and the daemon logs
  `google apps usage attached`; the phone still hides the Google Apps row
  by design until `googleAppsCharged(month)` (2027-04), and then shows it
  for an owner/admin. Gate `--full` green, **257** announced unsigned (266
  signed-in), extras 81, p9/p10 unchanged (the headless proposed set does
  not include this capability). Live binary `d97b120b9fc5`.
- **`usage-limit-event-v1` — why it is blocked.** There *is* a producer in
  the Bun host: `src/backend/agent/usage-limit-gate.ts` (provider usage
  limit detection, per-provider reset tracking, `resetsAt`/`agentCount`,
  `openbot/usageLimit`), plus `src/main` notification consumers. The Go
  host has no equivalent gate subsystem, so the event has no source; it is
  a real gap, not an unannounced contract. Porting needs the provider
  diagnostics (`src/backend/agent/provider-diagnostics.ts`) plus the gate
  state machine.
- **Other v0.88 codecs.** `gemini-live-voice-v1` is backed by the TS agent
  service (`startGeminiLive`/`askGeminiLive`, `src/main/team-api/route-gemini-live-voice.ts`)
  and needs a Gemini Live backend + API key; `host-shared-instructions-v1`
  and `workflow-builder-v1` are `src/main` routes not proposed by the
  headless set. None of them is announced by the Go host yet.

- B8 fixed and verified on the device with the virtual-display IME hidden.
  `a7f24cc` orders event writes and auth reset. `30d4960` fixes the remaining
  cause: the mobile send waited until the agent finished before receiving its
  202 receipt. Retest showed all three checklist updates during the turn.
- Live Go host: `9acfaeb`, SHA-256 prefix `0c314960ca96`. Gate `--full` green,
  255 capabilities. Virtual display, temporary ADB listener, and trace off.
- B10 fixed in the same session: the agents list preview now updates after
  every main-chat turn (Bun parity), verified on the virtual display
  (`PREVIEW VD 789`, `agents-changed` before `turn-completed`).
- B8 keyboard-open retest passed (2026-12-12 12:37): VD with the IME
  enabled (local policy); plain and todowrite turns updated live with the
  keyboard open (card 3 rows, answer rendered, `remote_peers=1`). The
  earlier freeze was the harness hiding the IME; the app-side card header
  still prints `3/` without the denominator.
- B13 follow-up (2026-12-12 11:30): the first quiet fix still leaked
  narration because a late tool_call_update wiped the tracker; now only a
  tool start/in-progress opens a segment and completions are ignored.
  Proven against the real provider on a temp copy of the device DB (quiet
  answer persisted as "RESULTADO: ok" while the model narrated first);
  binary `14712d04b0de` is live. Next scheduled routine should be the
  final confirmation.
- B12/B13 fixed (2026-12-12 10:30): unread counts now mirror the app's
  read boundary (routine/quiet/plan rows never keep a dot), and the six
  legacy plain routine prompts were stamped on startup so the Mensageiro
  chat shows only routine markers. Quiet routine answers now persist the
  post-tool final text (`finalTextTracker`), dropping provider narration.
  Device check: no dots on DeiviCel, no prompt bubbles in the Mensageiro
  chat; next scheduled routine run should confirm the clean quiet answer.
- B11 (2026-12-12 02:35): every model failed with "Invalid credential"
  because the host still ran with the `opencode-go` key from before the
  owner rotated `~/.secrets/env` at 01:59. Fixed by updating the Rodin
  config key and restarting the host with the current env; NetHunter
  (`opencode-go/deepseek-v4.1-flash`) answered `MODELO OK.` in ~6 s.
  The Zen free model (nemotron) accepted the turn, reasoned ~3 min, and
  ended with commentary only (provider behavior; prefer an
  `opencode-go/*` model). No secret values were printed; the agent
  workspace still has stale-key copies in logs/`wa-inbox.jsonl` (revoked
  key) to purge on request.
- Next checks: re-run with the keyboard open; investigate the missing
  denominator in the app's plan header. See [`bugs-current.md` §B8](bugs-current.md#b8--checklist-appears-only-at-turn-completion-fixed-on-device-with-the-keyboard-hidden).

## Estado (2026-12-11 ~18:00 -03) — handoff anterior
- **Missão da próxima IA**: analisar o código inteiro e resolver o
  **B8 (checklist só aparece no fim)** + outros bugs que notar.
  Ponto de partida: `bugs-current.md` §B8 (verificado, hipóteses
  ordenadas a/b/c) + §Onda (deferidos a–h com motivo) + método VD em
  [`virtual-display.md`](virtual-display.md). Não mexer no aparelho
  além de leitura, salvo o dono pedir.
- **Onda de auditoria 2026-12-11 FECHADA** (4 frentes paralelas;
  detalhe em `bugs-current.md` §Onda): `7b241c8` (sync/turn),
  `d277194` (wire), `ff19599` (textos EN), `db8bd56`+`2e1ab54`
  (higiene), `ef6e468` (teste e2e do stamp de rotina). Gate `--full`
  verde, régua intacta (255/p9 91.9%/p10 91.3%). Actions
  `48835846988` verde, binário **`bba1e2e7…`** deployado e
  validado no aparelho (turno sanity `90076e19`: envio ✓ resposta
  ✓ cauda estável, sem salto). Deferidos com motivo no tracker.
- **B9 (rotina no chat principal)**: fix `da84413` + refinamentos da
  onda. Validar no device: próxima rotina agendada deve renderizar
  só a linha de marcador (sem a bolha da instrução).
- **B8 VERIFICADO (sintoma, antes do fix de ordenação)**: dono confirmou —
  sem salto, mas a lista só aparece no fim. Host entrega 6
  `conversation-page` ao vivo por turno (ring seq367–439, turno
  16e6ab77); o ring não prova que o app aplicou cada página.
  Detalhe em `bugs-current.md` §B8.
- Worktree: `~/Projetos/.wt/server-go` (branch `go`, em `fc1cbda`;
  demais branches não tocadas nesta sessão); commits da sessão:
  `1ec46b6` (ingress), `6f1282f`+`757855a` (B1/B2 completion), `e9780d8`
  (E3 logs gateados + E4 status vivo), `867a39b` (race voz), `f14d013`
  (ports v0.88), `798553d` (swap credits-own), `8294bf4`
  (queue-hold-sign-in), `4da909e` (push relay URL), `d75054c`+`79b0069`
  (file-transfer E5), `7625aad`+`281da5f`+`6720b1d` (B6 plano ao vivo),
  `8b26a34` (B7 bolinha de não-lido). Fork: `sync/upstream-0.88` @
  `5bf596b5ad` verde e pushado (promoção = decisão do dono).
- Host: `openbot-go-hostd 0.0.1-go-headless`, binário **sha256 `bba1e2e7…`**
  (Actions `48835846988`; gate completo verde; backup atual
  `.bak-auditwave-20261211`, anteriores `.bak-b8pc-20261211`
  = `e6ccfb4f…` e `.bak-b8page-20261211` = `e393a53d…`)
  (gate `--fast` verde; B6/B7 retestados no virtual-display + uso
  físico; RAM ociosa assentada 33,9 MiB/9 threads).
- **B6/B7 fechados no host** (ver `bugs-current.md` §CORRIGIDO):
  plano todowrite atualiza in-place ao vivo (sync+invalidated,
  estruturado+streaming, flip no finish) e a tela não sobe mais
  no envio/final; bolinha de não-lido marca de verdade (threads
  principais sem registry row eram puladas em silêncio). Cartão
  do plano visível mid-turn no app instalado segue não confirmado
  (página chega completa; ver ressalva no B6). APK/canais OK
  (0 erros no support-log, canal HIGH+badge, perm granted).
  Backups em `/usr/local/bin/openbot-go-hostd.bak-*`.
- **B1/B2 fechados no host** (ver `bugs-current.md` §CORRIGIDO/B1/B2).
  Virtual-display opera com a tela principal desligada (`ensure_awake`
  acende a lockscreen sem desbloquear por ação; screencap direto em
  Dozing = preto — o virtual pausa no sono profundo).
- **Reboot provado** (2026-12-10 14:08:12, auto-start KSU→Go no minuto do boot).
- **Ingress corrigido** (`1ec46b6`): socket Signal dos conectores não cai
  mais a cada ~28s (3.152 quedas em ~25h → 0 em 164s no aparelho). Detalhe
  em `bugs-current.md` §CORRIGIDO.
- KSU: `/data/adb/modules/OpenBot` (acessível via `adb shell su -c …`).
- Log do host: `/var/lib/openbot/openbot-headless.log`.
- DB: `/var/lib/openbot/.config/OpenBot/openbot.db` (tabela `projection_thread_messages`).
- ACP: `/var/lib/openbot/bin/opencode-rodin` (opencode 2.4.6);
  config do host em `/var/lib/openbot/.config/opencode/opencode.json` (`experimental.todo:true`).
- Aparelho: POCO X7 Pro (DeiviCel), Android 16, root (KernelSU). NÃO reiniciado ainda.

## Não regredir (fixes já no `go`)
- `0debe58` — página serve `item_type='commentary'` (pensamento do Bun).
- `4619527` — commentary escrito em segmentos `<turnId>:thought[:N]` + mensagem `plan`.
- `668d622` — testes.
- `e017bca` — plano do **`rawInput.todos`** (opencode) + remove flood de sync.
- `3fd7cb9` — tracker + módulo `host_impl=go`.
- Antes: `84810c8/0c41221/e89969e` (claims V10, thought/plan/active-turn, botId),
  `a7cc433/f975151` (temp no disco + docs).
- **Lista de tarefas (K3) confirmada funcionando** pelo usuário; **conexão estável** (K1).

## Fila de trabalho (em ordem, ponta a ponta)
1. **Promoção do sync v0.88.0** (decisão do dono): candidato pronto e
   verde em `Deivisan/openbot@sync/upstream-0.88` (`5bf596b5ad`, merge
   limpo, overlay intacto, tsc 0, quality-gates 18/18 + bridge +
   remote-host PASS). Promover = fast-forward/merge em
   `headless-server-mode-0850` + re-deploy Bun no aparelho (rollback =
   pin `5221b9a222`). No Go já portados: `agent-thread-unread-v1`
   (extra vs Bun — Bun gateia off), `credits-hold-own-v1` (proposto),
   `queue-hold-sign-in-v1` (needles do classificador Bun). Denominador
   renormalizado: **294** (DONE 195 · PARTIAL 51 · MISSING 48).
2. **Caps em escopo bloqueadas com spec** (não anunciar sem produtor):
   `agent-error-link-v1` (produtor único = flavour Antigravity/Gemini;
   Rodin nunca emite — projeção pronta, wiring em
   `agent_events_apply_wiring.go:401`), `openbot-credits-events-v1`
   (sem wallet/gateway; seam `EmitOpenBotCreditsChanged` pronto,
   `CreditsProducer` nunca ligado), `usage-limit-event-v1` (exige o
   subsistema usage-limit-gate do Bun). `gemini-live-voice-v1` /
   `workflow-builder-v1` / `google-apps-usage-v1` /
   `host-shared-instructions-v1` seguem gated-off (paridade Bun).
3. **E5 — FECHADO** (2026-12-11): file-transfer tinha bug real
   (`host/404/not_found` ao abrir anexo — faltavam as rotas
   workspace/shared + framing file-open); corrigido e provado no
   virtual-display (viewer abre `teste-e5.txt`). Push: registro OK +
   relay URL da conta (antes "not configured"); envio segue gated
   held/away. Upload de anexo pelo app usa o caminho staged já
   existente (`refAttachmentUpload`), não re-testado no VD.
4. **Amostra longa de RAM ociosa** — **feita** (2026-12-11): host-only
   assentado **33,9 MiB / 9 threads** (`ram-idle-sample.sh`), alvo
   ≤80 MiB batido com folga. Resta só a amostra device-final com par
   ACP vivo se o dono quiser o número com agente.
5. **B3** segue fechado sem mudança no host (APK não reivindica
   `conversation-delta-item-type-v1`); decisão é aceitar vs atualizar o app.

## Gateway de debug (Camada 1, implementado em `796bed1`)
No control socket (`/run/openbot-headless/control.sock`), adicionar:
- `GET /v1/debug/peer` → claims do último peer (crus + expandidos), protocolo, sessão;
- `GET /v1/debug/capabilities` → set anunciado ao vivo;
- `GET /v1/debug/events?since=&limit=` → ring buffer (type/seq/bytes/itemType);
- `GET /v1/debug/turns` → ativos + último status.
Resolve B3 sem depender da tela. Local, sem nuvem, reversível.

## Ambiente / regras
- **`/tmp` é tmpfs (RAM)** — nunca builds/artefatos grandes lá. Use
  `~/.cache/openbot-debug`; `TMPDIR/GOTMPDIR` já apontam para `~/.cache/tmp`
  (`~/.zshenv`). OpenCode global avisa disso.
- Compilar: no PC (`GOMAXPROCS=8`) ou no celular (`GOMAXPROCS=2 taskset -c 0-3`).
  Gate: `gofmt -l`, `go vet ./...`, `go test` focado (o K5 flaky é conhecido).
- App oficial é **release, não-debuggable**; **não** instalar o APK fallback
  (`OpenBot-1.4.15.apk`, mesmo pacote `run.openbot.mobile`).
- Instalar/atualizar módulo: `adb push … /data/local/tmp/` + `adb shell su -c 'cp …'`.
- **Instrumentação temporária a remover** quando B1–B3 fecharem:
  `turns: todo-update …` (`go/internal/turns/agent_events_final_producer.go`) e
  `evt seq=…` (`go/internal/remote/events.go`).

## Como reproduzir/capturar
```sh
# reiniciar app do zero
adb shell am force-stop run.openbot.mobile
adb shell monkey -p run.openbot.mobile -c android.intent.category.LAUNCHER 1
# probe (log host + dumps de tela), saída em ~/.cache/openbot-debug/cap*
bash ~/.cache/openbot-debug/capture.sh ~/.cache/openbot-debug/cap-manual
# eventos / DB
grep 'evt seq=' /var/lib/openbot/openbot-headless.log
sqlite3 /var/lib/openbot/.config/OpenBot/openbot.db "SELECT turn_id,author,item_type,status,substr(message_json,1,60) FROM projection_thread_messages ORDER BY created_at DESC LIMIT 20;"
```

## Critério de pronto
Lista de tarefas renderiza; "pensando" fecha após a resposta; chat **não**
sobe/pisca ao enviar; com DeepSeek o raciocínio aparece ao vivo (ou fica claro
que é limitação do APK); gate verde; commits atômicos; reboot sobe o Go.
