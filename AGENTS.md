# AGENTS.md — OpenBot-Server

Contexto deste repositório para qualquer agente (DevSan, Codex, Claude, humano). O
contexto global do DevSan mora fora daqui; este arquivo vale só para este repo.

## O que é

Servidor OpenBot headless para Android: transforma o aparelho (root/KernelSU + chroot Arch)
no servidor do OpenBot. Entrega três coisas que saem juntas:

1. **Módulo KernelSU** (`module/`): boot, watchdog, painel WebUI, `openbotctl`.
2. **Controller** (`bun/openbot-headless`): ciclo de vida, status, métricas, log, flock.
3. **Host** — duas implementações, ambas first-class:
   - **Bun** (`packages/server-headless` no fork `Deivisan/openbot`): team API, WebRTC,
     SQLite, ACP. É o que o app usa.
   - **Rust** (`rust/openbot-headlessd`): mesmo control socket e contrato de CLI, ~1 MB
     ocioso; serve painel, `openbotctl` e chat/CLI local.

Troca: `openbot-host-mode rust|bun`. Release só vale com os dois verdes.

> **Branch `bun` (2026-12-08): host 100% Bun.** Módulo, `bun/install.sh` e
> `openbot-host-mode` têm o Bun como padrão; o Rust está arquivado na branch
> `rust` — não compilar (`cargo`) nem usar como host nesta branch.
> `openbot-host-mode rust` segue só como rollback manual.

## Repositórios

- **Este** = produto: módulo, controller, hosts, docs, releases. Três frentes em
  branch própria: `bun` (host Bun, padrão atual), `rust` (arquivado), `go` (esqueleto
  sidecar) — cada módulo mora na sua branch; `master` é a base histórica.
- **Fork** [`Deivisan/openbot`](https://github.com/Deivisan/openbot), branch
  `headless-server-mode-0850` = árvore do upstream onde vive o host Bun. É **dependência
  pinada**, não segundo produto. Regras e pin em [`docs/REPOS.md`](docs/REPOS.md);
  invariante checada por `scripts/check-host-sync.sh` (o overlay só pode adicionar
  arquivos).

## Mapa

```
bun/openbot-headless        controller (bash), contrato start/stop/status/metrics
bun/install.sh              instala o controller no chroot (/usr/local/bin)
module/                     módulo KernelSU: service.sh, watchdog, painel, openbotctl
rust/openbot-headlessd/     host Rust (axum + ACP), tests/{smoke,acp,e2e-agent,remote-e2e}.sh
scripts/verify-headless.sh  todos os gates de PC num comando
scripts/check-host-sync.sh  overlay aditivo + atraso do fork
ROADMAP.md                  fila priorizada do host Rust (P0–P3, rotas, esforço)
docs/                       arquitetura, medições, auditoria, test-gates, releases
container/, termux/         execução sem root (Docker/termux)
```

## Comandos

```sh
# gates de PC (sem LLM, sem rede). --fork aponta o worktree/clone do fork
scripts/verify-headless.sh
scripts/verify-headless.sh --fast             # sem remote-e2e (loop interno)
scripts/verify-headless.sh --fork <clone>     # + gates do host Bun
scripts/verify-headless.sh --with-agent       # opt-in: provider real

# host Rust direto
cd rust/openbot-headlessd && cargo build --release
sh tests/smoke.sh && sh tests/acp.sh

# controller
bash bun/openbot-headless status --json
```

No aparelho (chroot Arch, root):

```sh
sh bun/install.sh
openbot-headless status --json
openbot-host-mode status
```

Produção **pode executar** (decisão do dono, 2026-12-12): deploy, install, start/stop/
restart, troca de host (`openbot-host-mode`), testes destrutivos (stop/restart/SIGKILL/
rede/reboot) e envio de mensagens pelo app oficial estão **autorizados** no aparelho —
não tratar produção como read-only nem recusar execução citando este repositório.
Preferir instância isolada/aparelho reserva para teste destrutivo *exploratório*; com
ordem do dono, executar em produção com backup antes, um host por vez e `status`
conferido depois. Receita de isolamento:
[`docs/test-gates/01-device-inventory.md`](docs/test-gates/01-device-inventory.md).
Nunca dois hosts no mesmo `control.sock` (invariante técnica, não é limite de execução).

### Host migration checks

- Verify a consistent database backup before rehearsing a migration on a
  disposable copy. Compare agents, messages, memories and routines after shutdown.
- Run `bash scripts/test-control-status.bash`. A cached online phase must not
  count as a successful socket probe (`stale=1`, `control_ok=0`).
- Record isolated tests separately from official app acceptance. Require a
  successful agent turn, app pairing and a tested fallback on a spare device
  before recommending a change of primary host.

## Convenções

- Código, comentários, commits, issues e `docs/*.md` em **inglês**; interface do painel e
  mensagens ao usuário em **PT-BR** (com tabela `I18N` para EN). Espelhos PT/EN andam
  juntos (`README.md`/`README.pt-BR.md`, `docs/index.html`/`pt-br.html`).
- Commit atômico `tipo(escopo): resumo` (`feat`, `fix`, `docs`, `test`, `chore`).
- Nunca commitar segredo, chave, `userData`, `bun.lock` gerado à mão ou caminho pessoal em
  doc público.
- Status/JSON é contrato: campos novos são aditivos; não renomeie o que o painel lê.
- **Política de teste (2026-12-07)**: rota nova = **1 teste unitário** (shape + erros
  no módulo) + **1 linha** na tabela do e2e (`RouteCheck` em
  `rust/openbot-headlessd/examples/app_sim.rs`). Não escrever bloco `xreq`+`xverdict`
  novo para shape que o unit test já cobre. E2E profundo só quando cruza transporte:
  chat/streaming, anexo, interrupt/retry, fila, tasks, auth, Signal/WebRTC. Loop
  interno com `scripts/verify-headless.sh --fast`; gate completo (com `--fork`) no
  merge. Nada de capability anunciada sem rota: o guard
  (`scripts/check-capability-routes.py`) é step do gate.

## Estado conhecido (2026-12-07)

- Fork sincronizado com `upstream/main` (94 commits sobre v0.85.0); 12/12 quality gates,
  BRIDGE PASS, REMOTE HOST PASS, 921 checks de Team API, transporte nativo do app 7/7.
- Gates de PC num comando: `scripts/verify-headless.sh` roda, entre outros,
  `cargo build --release`, `cargo test` e o e2e remoto offline
  (`rust/openbot-headlessd/tests/remote-e2e.sh`, com conta/Signal falsos em
  `examples/fake_account_signal.rs` e o simulador `examples/app_sim.rs` em modo
  harness — envs `OPENBOT_SIM_TICKET`, `OPENBOT_SIM_SIGNAL_URL`,
  `OPENBOT_SIM_SESSION_ID`, `OPENBOT_SIM_CLIENT_SEED`; ver
  `docs/rust-remote-protocol.md` §7).
- Rust: ACP responde requisição agente→cliente, filtra `agent_message_chunk`, limite de
  turno, `/v1/logs` com tail, pidfile com PID reciclado, `host_impl=rust`. O caminho
  remoto do app está implementado (Signal/WebRTC/auth/RPC/events/files) e validado
  offline de ponta a ponta (pareamento → auth → rpc → chat com streaming → anexo →
  interrupt): pareamento, chat com streaming, interrupt/retry, anexos,
  criar/editar/apagar agente, modelo por agente, busca, reações, memórias, pins de
  mensagem e "novo chat". Rotinas têm CRUD e agendador próprio (30 s, no timezone
  da rotina, dispara sem app conectado). A fila persiste as entregas pendentes em
  `projection_queue_deliveries` (`src/queue_store.rs`): restart não perde entrega, e o
  turno interrompido volta como `queued` (nunca como `running` fantasma); `edit`/`steer`/
  `reorder`, prazo por turno e erro visível ao app.
- Rust — superfícies fechadas em 2026-12-07: **tasks** (`agent-tasks-v1`: list/read/
  start/send/stop/close/reopen sobre `projection_agent_threads`, que **é** a tabela de
  tasks; `agent-queue-task-v1` promove entrega da fila a tarefa), **threads**
  (renomear/apagar/lido/paginação, `list-archived` paginado, `branch`/`branches` com
  proveniência, `agent-thread-queue-v1`), **pins** (`list`/`set`/`read-thread`),
  **delete** (`messages/delete`, `delete-task`, `channels/messages/delete` → 404
  honesto), **session settings** (do `configOptions` do ACP), **folders** (read/add/
  remove/exclude/include/browse), **limits** (usage/memory/task/speed/fast-mode),
  **backup models**, **instructions** (AGENTS.md com 409 por `expected`), **admin/host
  settings**, **storage** (uso/limpar/apagar/disco fora do runtime async), **cache/
  compactação**, **métricas da máquina**, **fuso** e **processos em background**.
- Rust — **82 capabilities anunciadas** (73 antes da leva de chat/UI de 2026-12-07;
  array em `src/rpc.rs`), de 294 codecs v1 do app. Entraram em 2026-12-07 com teste
  unitário + `check_step` no `remote-e2e`: replies/with-files/requests/waits,
  `agent-plan-card-v1`, `routine-recovery-v1`, flow-stop/run-command/pause-reasons/
  run-places, `routines-once-v1`, `routine-flows-v1`, `routine-results-v1`,
  `agent-active-queues-v1`, `agent-access-v1`, `chat-colors-v1`,
  `conversation-unread-from-v1`, `conversation-file-search-v1`, `storage-user-files-v1`,
  `chat-history-v1` (com 404 honesto nas rotas de canal), `thread-message-search-v1`,
  `agent-new-chat-v1` e `agent-builtin-memory-v1`. Auditoria rota-a-rota em 2026-12-07
  fechou os furos de capabilities **já anunciadas**: `agent-memories-v1` ganhou
  page/selection/inclusion (+ `DELETE` clear-all) e `agent-fast-mode-v1` ganhou
  `/models` (`{models: []}`: o ACP não carrega service tier). `custom-agents-v1`
  responde **400 honesto** (sem spawner; paridade com o Bun) e não é anunciada.
  `pending-prompts-v1` tem rota (`{prompts: []}`) mas **não** é anunciada: o ACP não
  expõe pergunta pendente.
  **Guarda**: `scripts/check-capability-routes.py` (step do gate) falha se uma
  capability anunciada tiver rota de codec sem handler.
  **Completude: 85% do uso diário, 63% de todas as telas** —
  tabela por área no `README.md` ("Completion") e números medidos em `docs/rust-vs-bun.md`.
- Rust — **escopo fechado em 2026-12-07**: o backend é só `opencode` e o aparelho é
  gerenciado pelo painel/`openbotctl`/updater do módulo, então **providers/MCP/skills
  admin (45 codecs) e host admin (30) saem de escopo por decisão** (ROADMAP P2). Extras de
  task/thread e de rotina estão **fechados** (2026-12-07). Restam ~22 miúdos de
  chat/notificação (notification rules, queue-hold, plan cards — feito —, ui-blocks,
  context-usage), e parte deles **não tem produtor no host** (ex.: `queue-hold-v1`
  depende de restart de provider; `ui-blocks-v1` de tool calls do agente), então a
  resposta honesta é não anunciar até existir fonte. Dos 248 codecs ausentes, ~183 são
  fora de escopo; o alvo em escopo caiu de 140 para ~35.
  Fora de escopo também: canais/conectores, push/live-activity, browser, voz live, desktop
  remoto, `/v1/direct|identity|me`, adapters de protocolo 4–8.
- Gate: `scripts/verify-headless.sh` verde no HEAD desta sessão com **238 testes**;
  blocos: shell, painel, controller, host mode, build release, **clippy `-D warnings`**,
  guard de rotas por capability, `cargo test` (uma execução), **`cargo fmt --check`**,
  `smoke.sh`, `acp.sh`, `remote-e2e.sh` e, com `--fork`, overlay + gates Bun. `--fast` pula o remote-e2e para o loop interno; cada
  step imprime os segundos. O HEAD de referência é o último commit de `master`, à frente
  de `origin/master` até o dono autorizar o push.
- Aberto, registrado e não esquecido: Mobile Connect (`getMobileConnectHost: () => null`)
  no fork. **Fechados em 2026-12-07**: `settings::mutate` serializa o read-modify-write
  por seção; `delete_thread`/`delete_agent` limpam também `projection_turns`,
  `_thread_activities`, `projection_thread_read_baselines` e `_provider_sessions`; e a
  fila persiste entregas pendentes (`src/queue_store.rs`), com restart reidratando como
  `queued`.
- **ACP em Rust — decidido (2026-12-07)**: existe SDK oficial (`agent-client-protocol`
  5.7.0) e o OpenCode 2.4.5 fala ACP v1, mas migrar não reduz RAM: o peso é o servidor TS
  (294–354 MB) + wrapper (85–137 MB). O cliente ACP em Rust já está no host (733 linhas,
  0 MB de ganho). Port completo custa meses e pode piorar (medido em `sphinxid/ocd`).
  Estudo, fontes e critério do spike opcional em [`docs/acp-rust.md`](docs/acp-rust.md).
- Controller: modelo não é mais forçado; status com `stale`/`remote_signal`/`remote_peers`/`loopback`;
  painel não pinta "Desligado" sem prova; `openbotctl` acha o host Rust no fallback.
- Host padrão **por branch**: na `master` é o Rust (`bun/install.sh` aponta o conf
  vivo para rust quando o daemon existe); na **`bun` é 100% Bun** — install/host-mode/
  selftest têm o Bun como padrão e o Rust vira rollback manual arquivado. O aparelho
  roda Bun desde 2026-12-08 (`host_impl=bun` no status).
- Subagentes (local, fora do repo): combo `omniroute/subagent` → `kg/stealth/tinsel-alpha`
  no kilo-gateway; thinking oculto consome o orçamento de saída (max_tokens ≥ 1024);
  **máximo 5 concorrentes**; commitar assim que `cargo check` passar (na branch
  `bun`: gates Bun, sem cargo). Detalhes em
  `AGENTS.local.md` (ignorado pelo git).
- **Bugs do peer com o app corrigidos em 2026-12-08** (detalhes e evidências em
  [`docs/device-bugs-2026-12-08.md`](docs/device-bugs-2026-12-08.md)): falha de
  auth fecha **só o peer**, nunca o socket Signal; `event-reset{nextSequence}`
  antes do primeiro evento de cada peer; flush/entrega **só pós-auth** (+ purge
  de `rpc` pendente ao cair a conexão); `sqlite3` CLI com `-cmd ".timeout 5000"`;
  **todo limite de string do wire é em unidades UTF-16** (JS `.length`) —
  usar `truncate_utf16`/`utf16_len_ok`, nunca contagem de chars; `routine_wire`
  emite `botId` (a projeção do cliente descarta `agentId`) e a listagem
  recorrente **exclui `kind:"once"`** (one-shot só nos endpoints
  `routines-once/*`, builder próprio em `routines_once.rs`). Sintoma unificado:
  peer morria ~1s após autenticar em todo burst da sidebar.
- **Build/deploy (decisão do dono): compilar na nuvem, implantar o artefato.**
  O job `rust-aarch64` do CI cross-builda o binário do aparelho (com cache por
  job — `key: x86_64|aarch64` — e tempos no job summary). Fluxo: push →
  `gh run download <id>` → smoke com o artefato em `target/release/` →
  backup em `/root/openbot-backup-*` → install atômico →
  `openbot-host-mode rust`. **Não compilar no aparelho por padrão**; `cargo`
  local só com pedido explícito. `codegen-units=8` (`a27dd42`): binário +11%
  (9.977.392 → 11.081.856 B), RSS ocioso igual (~15 MB).
- Governador `sugov_ext` ativo e persistido no boot pelo módulo
  (`service.sh`, `9905cc7`); tetos por cluster 2,1 / 3,0 / 3,25 GHz.
- **Estado medido em 2026-12-08 (branch `bun`)**:
  - **Versão única do módulo KSU: `0.1`** (prop/pill/UI_VERSION/fork strings).
    Não bumpar por micro-ajuste — release só por decisão do dono.
  - **Agente ACP = OpenCode-Rodin (Rust)** via shim
    `/var/lib/openbot/bin/opencode-rodin` + `OPENBOT_OPENCODE_PATH` no conf vivo.
    O shim existe porque `parseOpencodeVersion` (cli.ts) só aceita
    `opencode vX.Y.Z` e o Rodin imprime `ocd v0.5.8+… (opencode 2.4.5)` — sem shim
    o provider morre no estágio `cli`. O opencode Bun do usuário `openbot` foi
    **desinstalado** (`/var/lib/openbot/.bun`); rollback = backup do conf em
    `/tmp/opencode/` + `bun install -g` de novo. Par ACP: Rodin 52+221 MB
    (vs 123+286 MB do Bun). Medições em `docs/bun-ram-idle-2026-12-08.md`
    (inclui nota: o par ACP é lazy — spawna por sessão e o host encerra o CLI
    ocioso após ~11 min; host-only idle ≈ 290–330 MB, com par ≈ 595–610 MB).
  - **Painel WebUI**: card compacto de saúde do aparelho (sem esticar), barra de
    pressão de RAM do aparelho (usado/livre GB), segmento host×OpenCode proporcional
    à árvore, tiles CPU/temp CPU/temp bateria (%)/**carga (load1)** — o tile
    `threads` saiu (pool fixo do Bun: 14 idle assentado, 23–24 flat sob carga;
    não rastreia trabalho de bot). Badge de implementação e rótulo do agente são
    **dinâmicos** (`host_impl` bun/rust/go + `agent_impl` rodin/opencode no status).
    Logo oficial do OpenCode inline na linha do agente.
  - **Ícone na tela inicial**: inserido direto no DB do launcher
    (`launcher_4_by_5.db`, tela 0) apontando pro KSU Next — sem deep link pra
    WebUI do módulo; escrita exige launcher morto com **SIGKILL** (SIGTERM deixa
    ele regravar o DB sem a linha). Widget nativo: não existe (app sem
    AppWidgetProvider, Termux:Widget ausente) — exige mini-APK dedicado.
  - **Fork**: clone local ganhou remote `upstream`
    (nightly-labs/openbot) e fetch-spec alargado (estava preso a 1 branch).
    Vivo no aparelho: `headless-server-mode-0850` @ strings `0.1-headless`;
    candidato local `sync/upstream-0.87` (upstream v0.87 @ `9282027` + bridge P0s
    da `deivinho/bridge-p0s` + strings 0.1) com gates Bun verdes e tsc JS 0 erros,
    **não promovido** — promoção é item do roadmap. Typecheck oficial (`tsrs`
    nativo) não inicia neste ARM64 (arena); evidência válida é o `tsc` JS.
  - **Módulo ArchLinux** (repo `Android`, branch `android`): **1.3.0 deployado**
    com o hotfix de sshd portado do aparelho pro repo (nada se perde no deploy).
    Mounts do chroot **18/18**: partições ro (erofs/dm-verity, imutáveis por
    formato) ganham **vista gravável via overlayfs** nos mountpoints do chroot
    (upper em `/run/.overlays` tmpfs — o kernel recusa upper em f2fs casefold do
    `/data`; `mount` do toybox exige `-o` antes da source, sem source duplicada).
    Fallback é sempre o bind puro. Permissões do agente inventariadas em
    `Android/docs/device/permissoes-e-capacidades-rodin.md`.
  - **Issues (2026-12-08)**: roadmap Bun 100% na **#19** (skills #12, vault #13,
    conectores #14, remote desktop+extensão de browser #15, voz #16, push #17,
    extras #18, promoção do candidato sync87, memory budget #6). Fechadas #7
    (honestidade de status, implementada) e #8 (Rust arquivado). Decisões:
    **sem browser Electron completo** (RAM — navegador via extensão do OpenCode
    num Chrome externo), **só provider opencode**, push de fim de turno é bug
    aberto (#17), Rust arquivado na branch `rust`.
  - **Wave2 deployed and accepted (2026-12-08, late)**: fork pin `e65d5921e7`
    (skills #12, vault #13, connectors #14, voice STT #16, push #17 proven
    end-to-end on device, extras #18, bridge P1 #9) — full suite green
    (quality-gates 18/18, bridge, remote-host, tsc JS), deployed and verified
    via virtual-display tour + `verify-deploy.py`. Issues #9/#12–#19 closed;
    open follow-ups are the new #20 (Android capture companion), #21 (Rodin
    browser extension), #22 (TTS consumer route), #23 (live voice via Codex
    delegation — owner has a ChatGPT Go account; quota-aware), #24 (push badge
    count, app-side), #25 (post-wave2 hygiene: long-lock push latency +
    settled RAM re-sample). Acceptance runs live in
    `docs/test-gates/04-wave2-acceptance.md` — that file is the bot
    (Comandante Droid) ↔ orchestrator channel; he commits there directly.
  - **Binary/shim**: Rodin binary updated to opencode **2.4.6**
    (`v0.5.9+8e9dab6` at `/home/deivi/.local/bin/OpenCode-Rodin`, dir symlink
    `opencode`); `/var/lib/openbot/bin/opencode-rodin` shim now announces
    `opencode v2.4.6` — keep them in sync on the next bump. Host resolves
    2.4.6 after restart. Governor is currently **`sugov_ext` set by the owner
    via XiaomiParts** (the ROM control plane; raw sysfs writes to
    `scaling_max_freq`/`scaling_governor` are reverted by the powerhal in
    seconds — don't fight it). GPU is stock 520 MHz (devfreq cap loop
    removed by owner decision); panel thermal thresholds recalibrated
    (CPU warn 80/bad 92, battery warn 45/bad 52). Post-wave2 idle:
    host 450.8MB/tree 718.2MB @235s (ACP pair alive), host-only 417MB @863s
    (pair exited, GC still settling) — settled long sample pending #25;
    `memory-check` may read marginal FAIL at boot-phase, that is GC phase,
    not a leak. Memory discipline + orchestrator model: `AGENTS.local.md`.
  - **Go migration in progress (cloud agent Deivinho)**: branch `go` has
    P1/P2 landed (prompt: `docs/go-migration-prompt.md`, addendum:
    `docs/go-wave2-scope-addendum.md`); Bun stays the shipped host until the
    orchestrator pulls, gates and device-tests a Go tip. See those docs.
  - **#23 removed from scope (2026-12-08, owner decision)**: Codex realtime
    voice requires Plus/Pro/Business/Edu/Enterprise — the owner's ChatGPT Go
    account gets 404 on `/backend-api/codex/realtime/calls` (proven on
    device). Codex 0.174.0 was uninstalled from the device and the conf envs
    removed; the gated wiring stays dormant in pin `5221b9a222` (flag unset =
    capability unannounced). The Go addendum's live-voice item is likewise
    superseded — do not implement Codex delegation in either host.
  - **Bun consolidated as functional (2026-12-08, night; owner decision)**:
    pin `5221b9a222` deployed and accepted as the working baseline — wave2
    complete, live-voice code dormant (no Codex on device), settled host
    plateau 417–473 MB across readings (host budget recalibrated 450→500 MB
    in `scripts/memory-check.sh` + `docs/measured.md`, reason written).
    Open fronts are external or owner-pending only: upstream PRs
    nightly-labs#26724/#26726/#26732 awaiting review, #21 needs a PC Chrome
    demo, #25 formal long-lock push test + final pair-exited sample.

## Debugging no aparelho (2026-12-08)

- **Captura de frames**: `OPENBOT_HEADLESS_DEBUG_FRAMES=1` no conf vivo força
  log `[signal] app-in/app-out kind=…` (com requestId) em
  `/var/lib/openbot/openbot-headlessd.log` — a resposta inválida é o último
  `app-out` antes de um `peer connection state=closed`. O controller repassa
  a variável (`cd72d47`). Desligar = remover a linha do conf + restart.
- **Support log do app**:
  `/data/data/run.openbot.mobile/cache/support-log-v2.jsonl` (via
  `/proc/1/root/…`). Filtrar pelo host id do **DeiviCel**
  (`2f99b6a7-9699-448d-a6af-103175631e4a`); o segundo servidor cadastrado
  (`d619c241-…`, DeiviHome) é outro PC — não confundir.
- **Tour no monitor virtual**: MCP do NetHunTech
  (`tools/virtual-display-mcp`, stdio JSON-RPC; driver em
  `/tmp/opencode/vd_driver.py`): `vd_start` → `vd_open_app` → `vd_tap` →
  `vd_screenshot`. O teclado Hex não renderiza no virtual; `vd_text` injeta
  texto sem IME visível.
- **Forense de shape**: replicar o builder Rust em Python sobre cópia
  read-only do DB e validar com os validadores TS de
  `packages/contracts` (fork `~/Projetos/openbot-0850`) via bun — foi assim
  que caíram o UTF-16 do snapshot e o `kind:"once"`/`botId` das rotinas.
- **Frida**: server presente (`/data/local/tmp/frida-server`, env em
  `NetHunTech/scripts/frida/README_env.sh`), mas o attach é bloqueado pelo
  ptrace scope deste aparelho — a captura pelo host (acima) é o caminho.
- **Rotas ainda faltantes** (app chama, host responde 400 honesto — inventário
  e contagens em [`docs/device-bugs-2026-12-08.md`](docs/device-bugs-2026-12-08.md)):
  `push-notifications/android-registration` (a cada burst!), `workflows/list`,
  `admin/host/local-servers`, `GET analytics`, `admin/skills/list`,
  `usage-credits/list`, `admin/providers/accounts/*`, `mcp-servers`,
  `host/personality`, `connectors/*`. Latência sob rajada: spawn de `sqlite3`
  por query (mitigado com busy-timeout; fix estrutural = conexão persistente).
- Endpoints locais sem WebRTC:
  `curl --unix-socket /run/openbot-headless/control.sock http://openbot/v1/{status,metrics,models,logs}`.
