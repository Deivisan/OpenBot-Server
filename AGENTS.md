# AGENTS.md — OpenBot-Server

Contexto deste repositório para qualquer agente (DevSan, Codex, Claude, humano). O
contexto global do DevSan mora fora daqui; este arquivo vale só para este repo.

## O que é

Servidor OpenBot headless para Android: transforma o aparelho (root/KernelSU + chroot Arch)
no servidor do OpenBot. Entrega três coisas que saem juntas:

1. **Módulo KernelSU** (`module/`): boot, watchdog, painel WebUI, `openbotctl`.
2. **Controller** (`bun/openbot-headless`): ciclo de vida, status, métricas, log, flock.
3. **Host** — três implementações, papéis distintos (não são três produtos):
   - **Rust** (`rust/openbot-headlessd`, branch `rust`): host de referência desta
     árvore; mesmo control socket e contrato de CLI; serve painel, `openbotctl`,
     chat/CLI local e o caminho remoto do app. Medido em 2026-12-12: binário
     AArch64 musl estático **14.401.880 B** e PSS do host **9,5 MiB** ocioso com
     ACP falso (16,9 MiB num turno, 9,9 MiB após o reaper); o agente OpenCode
     real e o celular **não** foram medidos. 1,2 MB/~5 MB são do host pequeno
     inicial (2026-12-06); não citar como atual.
   - **Bun** (`packages/server-headless` no fork `Deivisan/openbot`): referência
     de protocolo e rollback.
   - **Go** (branch `go`, divergente, fora desta árvore): candidato a host
     completo, desenvolvimento pausado pelo dono em 2026-12-09, sem decisão de
     merge/arquivamento registrada. Não afirmar que Rust foi arquivado nem que
     Go é o host atual.

Troca: `openbot-host-mode rust|bun`. Release só vale com os gates verdes de
verdade (ver estado de CI abaixo — hoje não estão).

## Repositórios

- **Este** = produto: módulo, controller, host Rust, docs, releases. Várias
  branches (`master`, `rust` = trabalho atual do host Rust, `go`, `bun`, `main`,
  tópicos) — nunca afirmar branch única. Índice de docs (vivos vs snapshots):
  [`docs/README.md`](docs/README.md); contrato: [`docs/spec.md`](docs/spec.md).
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

# Tear (dev-only, fora dos gates): property tests da fila.
# Compile no DeiviHome; o primeiro run busca o commit pinado do tear-pbt.
cd tools/tear/pilot-queue && cargo test

# host Rust direto
cd rust/openbot-headlessd && cargo build --release
sh crates/openbot-headlessd/tests/smoke.sh && sh crates/openbot-headlessd/tests/acp.sh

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

## Convenções

- Código, comentários, commits, issues, `CHANGELOG.md`, READMEs e docs vivos de
  referência em **inglês**; docs internos de operação/handoff/auditoria podem ser
  **PT-BR** (escritos para o dono: `docs/compile-handoff.md`, `REPOS.md`,
  `RELEASES.md`, auditorias datadas, este arquivo); interface do painel e
  mensagens ao usuário em **PT-BR** (com tabela `I18N` para EN). Espelhos PT/EN
  andam juntos (`README.md`/`README.pt-BR.md`, `docs/index.html`/`pt-br.html`).
  Qual doc é vivo vs snapshot: `docs/README.md`.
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

## Estado conhecido (atualizado 2026-12-11, pós-fase-2, HEAD `4b9822a`; itens datados abaixo são histórico da data citada)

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
- Rust — **135 capabilities anunciadas** (134 após a fase 2; a revisão local de
  2026-12-12 acrescentou `agent-thread-unread-v1`, o lote de badges, e removeu
  a chave `absent` que fazia o app oficial expandir o baseline para 284).
  Histórico: 144 após a fase 1; a fase 2
  desanunciou 16 sem consumidor e reanunciou 6 com consumidor real —
  backup-models/effort, memory/task limit, builtin-memory e
  host-agent-limit — 144 - 16 + 6 = 134; 147 até a fase 1 de correção de
  2026-12-11, que desanunciou `agent-folders-v1`, `local-servers-v1` e
  `remote-chat-content-v1` por serem no-op/não verificadas — as rotas seguem
  servidas; auditoria de 2026-12-08 sobre o código,
  **recontagem em 2026-12-11**: 145 no HEAD `179a9cd`, 146 no HEAD `0cfe876`
  com `context-compact-v1`, e **147 após o flip de anúncios** —
  `side-question-v1` + `side-question-threads-v1` anunciadas, `agent-waits-v1`
  desanunciada por falta de produtor); 131 são nomes terminados em
  `-v1` e 13 não têm o sufixo `-v1` (10 markers — `media-`, `eml-`, `zip-`, `mp4-`,
  `svg-`, `any-file-attachments`, `conversation-pagination`, `agent-runtime-snapshots`,
  `conversation-unread`, `agent-activity` — mais `local-providers`,
  `local-providers-v2`, `local-providers-v3`). Das 147 anteriores, **114 têm rotas de codec
  atribuíveis nos contracts do fork pinado** e **33 não têm** (os 13 sem `-v1` + 20
  nomes `-v1` cujas rotas vivem em arquivos multi-capability ou são host-only).
  As 5 da rodada 3 antes do flip: `browsing-memory-v1`, `memory-review-v1`,
  `claude-user-setup-v1`, `shared-tables-v1`, `feedback-withdraw-v1`.
  O desdobramento antigo "114 nomes v1 estritos + 31 markers" (soma 145, na
  recontagem de `179a9cd`) **não se reproduzia** — o real então era 132 nomes
  `-v1` + 13 sem `-v1`; após o flip era 134 + 13 = 147; depois da fase 2,
  121 `-v1` + 13 sem `-v1` = 134; **a revisão de 2026-12-12 acrescentou
  `agent-thread-unread-v1` e ficou em 122 `-v1` + 13 sem `-v1` = 135**
  (guard PASS 135/248). Array em
  `crates/openbot-rpc/src/rpc.rs`. Entraram em 2026-12-07 com teste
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
  `pending-prompts-v1` e `pending-approval-v1` são anunciadas desde 2026-12-08:
  o cliente ACP segura `session/request_permission` quando um cliente capaz
  anunciou a UI de aprovação, e as duas capabilities são projeções do mesmo
  registro de pendentes (`src/pending_registry.rs`).
  **Guarda**: `scripts/check-capability-routes.py` (step do gate) falha se uma
  capability anunciada tiver rota de codec sem handler. **Histórico (2026-12-10)**:
  o guarda, como estava no HEAD, só procurava arms dentro do corpo de
  `dispatch_http` — depois do split em crates o `dispatch_http` só delega para
  `dispatch_part1`–`4`, então rodado como estava ele encontrava **0 arms servidos**
  e reportava 222 FAILs espúrios. O fix landed em `b7cad08` (o guarda agora lê as
  quatro partes e endurece contra falso-positivo) e o guarda **passa** após o flip
  (147 capabilities, 246 rotas então; **pós-fase-2: PASS 134 capabilities,
  217 rotas**; **2026-12-12: PASS 135 capabilities, 248 rotas**, contra o pin
  `7ca17a9b41` e os contratos oficiais `v0.88.0`/`main`).
  **Completude medida (2026-12-08)**: rotas presentes 526/749 (70,2%), codecs v1
  totalmente despachados 146/294 (49,7%) e cobertura útil estimada em ~50–55%
  descontando os ~140–150 pares honest-400.
  **Recontagem (2026-12-11, HEAD `179a9cd`, fork pinado `7ca17a9b41`)**: 506 match
  arms em `dispatch_part1`–`4` → 713 pares (método, path-template), 713
  distintos; rotas de contrato atendidas **568/587 distintas (96,8%)** (611/630,
  97,0%, contando os arquivos multi-capability); codecs v1
  totalmente despachados **191/195 com rotas atribuídas (97,9%)** — os denominadores
  **749 e 294 não se reproduzem** com o método do próprio guarda, e o antigo **274**
  contava 79 capabilities sem rota parseada (o certo é 195 codecs v1 com rotas
  atribuídas; os contracts declaram 306 nomes `-v1` no total).
  **Recontagem pós-leva código-100% (2026-12-11, HEAD `0cfe876` + flip, mesmo
  método)**: 509 match arms → 715 pares distintos; rotas de contrato atendidas
  **570/587 (97,1%)** (613/630, 97,3%, com multi-capability — summary/export da
  transferência de instância entraram atendidos, sem anúncio); codecs v1
  **191/195 (97,9%)**; anunciadas **147 então, 134 pós-fases 1–2** (recontagem
  de rotas/codecs não refeita depois das fases). Restam 17 rotas não atendidas
  (família instance-transfer 12, telegram 3, watch-relay 2).
  Cobertura útil ~50–55% segue como estimativa de 08/12, não remedida — e o
  percentual de rotas atendidas agora conta rotas honest-400/empty-shape como
  atendidas, então não é um número de cobertura útil. Os antigos
  "90% do uso diário / 75% das telas" não tinham medição reproduzível e foram
  retirados em 2026-12-10 — junto com a tabela por área — dos `README.md` /
  `README.pt-BR.md` e do `ROADMAP.md` (números medidos em
  `README.md` "Completion"); os números da auditoria de 08/12 ficam como
  histórico, não como medição atual.
- Rust — **escopo revertido em 2026-12-08 (Rust 100%)**: o dono mandou migrar tudo, inclusive
  o que o P2 de 2026-12-07 tinha recusado — **providers/MCP/skills admin (45 codecs) e host
  admin (30) estão implementados** (ROADMAP P2). Extras de
  task/thread e de rotina estão **fechados** (2026-12-07). Restam as áreas §5.6–§5.10
  (canais/push/voz, desktop/browser/protocolo, CRM/email/vault/workflows/credits/mailbox,
  segurança, release/docs), e parte delas **não tem produtor no host** (ex.: `queue-hold-v1`
  depende de restart de provider; `ui-blocks-v1` de tool calls do agente), então a
  resposta honesta é não anunciar até existir fonte. O alvo agora é 100% dos codecs v1
  (o "294" da auditoria de 08/12 não se reproduziu na recontagem de 10/12 — ver
  "Completude medida" acima — então o alvo é dito sem denominador até nova auditoria).
  Em andamento: canais/conectores, push/live-activity, browser, voz live, desktop
  remoto, `/v1/direct|identity|me`, adapters de protocolo 4–8.
- Gate/CI (honesto, 2026-12-11): `scripts/verify-headless.sh` é o script de
  gate, mas **não está verde confirmado no HEAD atual** — no GitHub Actions só
  3/8 crates (core, queue, signal) foram confirmados verdes por partes, o
  `cargo check` do review do Claude cobriu 6/8, e o resto compila/testa no PC
  do dono (`docs/compile-handoff.md`). Nunca afirmar "gate verde" sem a
  execução. Marcadores de teste: **684** `#[test]`/`#[tokio::test]` em
  `crates/*/src` por grep em `4b9822a` (2026-12-11; eram 542 numa medição
  anterior do mesmo dia e 403 em 2026-12-08);
  blocos: shell, painel, controller, host mode, build release, **clippy `-D warnings`**,
  guard de rotas por capability, `cargo test` (uma execução), **`cargo fmt --check`**,
  `smoke.sh`, `acp.sh`, `remote-e2e.sh` e, com `--fork`, overlay + gates Bun. `--fast` pula o remote-e2e para o loop interno; cada
  step imprime os segundos. O HEAD de referência desta branch é o último
  commit de `rust` (`4b9822a` na atualização de 2026-12-11).
- **Split em crates (branch `rust`, PR #10, em correção 2026-12-08)**:
  o dispatch monolítico de ~3.300 linhas foi fatiado em 4 funções
  (`dispatch_part1..4` em `crates/openbot-rpc/src/rpc.rs`) porque um único
  `rustc` passava de 17 GiB de RSS (OOM local e no CI); o ciclo de dev-dep
  `openbot-core → openbot-rpc` foi removido (testes HTTP do core movidos para
  `crates/openbot-rpc/src/core_http_tests.rs`) e `handle_text` deixou de ser
  `#[cfg(test)]`. No CI, `CARGO_BUILD_JOBS=1` + `timeout-minutes: 120` +
  `concurrency` cancel-in-progress (o pico é de um `rustc` só); no gate local,
  multi-core explícito (`CARGO_BUILD_JOBS=$(nproc)` no `verify-headless.sh`).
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
- Host padrão é o Rust, agora **de fato**: `bun/install.sh` semeia
  `/etc/openbot-headless-{rust,bun}.conf` e aponta o conf vivo para rust quando
  `/usr/local/bin/openbot-headlessd` existe; `openbot-host-mode` cria os dois sob demanda
  (`OPENBOT_ROOT` para teste). Coberto pelo bloco `host mode` do gate.
- Subagentes (local, fora do repo): combo `omniroute/subagent` → `kg/stealth/tinsel-alpha`
  no kilo-gateway; thinking oculto consome o orçamento de saída (max_tokens ≥ 1024);
  **máximo 5 concorrentes**; commitar assim que `cargo check` passar. Detalhes em
  `AGENTS.local.md` (ignorado pelo git).
- **Bugs do peer com o app corrigidos em 2026-12-08** (detalhes e evidências em
  [`docs/device-bugs-2026-12-08.md`](docs/device-bugs-2026-12-08.md)): falha de
  auth fecha **só o peer**, nunca o socket Signal; `event-reset{nextSequence}`
  antes do primeiro evento de cada peer; flush/entrega **só pós-auth** (+ purge
  de `rpc` pendente ao cair a conexão); `sqlite3` CLI com `-cmd ".timeout 5000"`
  (mitigação da época; superseded 2026-12-11 pela conexão persistente `rusqlite`
  da rodada 2, `4d610e0` — spawns diretos de `sqlite3` ainda existem em
  `openbot-features-a`);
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
- **Versão:** fonte única é a versão do workspace Cargo — **0.0.5** em todos os
  crates (`OPENBOT_HEADLESS_VERSION` default `0.0.5-headless`).
  `module/module.prop` e o bundle AArch64 local também são 0.0.5; os artefatos
  binários **publicados** ainda são 0.0.4 até a tag/release.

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
  `usage-credits/list`. Já servidas desde 2026-12-08 e fora desta lista:
  `admin/host/local-servers` (HA-6), `GET analytics` (HA-9), `admin/skills/list`
  (Lane E), `admin/providers/accounts/*` (Lane F), `mcp-servers` (Lane B),
  `host/personality` (HA-1), `connectors/*` (routes-400-fix). Latência sob rajada: o
  spawn de `sqlite3` por query foi eliminado no caminho quente pela conexão
  persistente `rusqlite` (rodada 2, `4d610e0`); spawns diretos de `sqlite3` ainda
  existem em `openbot-features-a`.
- Endpoints locais sem WebRTC:
  `curl --unix-socket /run/openbot-headless/control.sock http://openbot/v1/{status,metrics,models,logs}`.
