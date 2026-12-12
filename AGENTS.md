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

> **Branch `go` (2026-12-08): papel redefinido.** O Rust foi arquivado
> (branch `rust` = blueprint) e o Bun virou o host shipped (branch `bun`,
> wave2 completa e deployada). Nesta branch o Go deixa de ser sidecar
> atrás do Rust e vira **candidato a host completo** (`host_impl=go`),
> incluindo os módulos da wave2. Brief completo, fases e critérios:
> [`docs/go-migration-prompt.md`](docs/go-migration-prompt.md) — esse
> arquivo é também o log vivo de progresso da migração. O esqueleto em
> `go/` é só o ponto de partida; nada aqui está deployado.

## Repositórios

- **Este** = produto: módulo, controller, host Rust, docs, releases. Uma branch: `master`.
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
- Skills Go de referência (adotadas pelo dono, 2026-12-09):
  [`samber/cc-skills-golang`](https://github.com/samber/cc-skills-golang)
  (46 skills `golang-*` instaladas em `~/.config/opencode/skills/` no aparelho) —
  lanes de código Go devem carregar a skill do domínio (`golang-how-to` orquestra
  as demais; `golang-context`, `golang-error-handling`, `golang-safety`,
  `golang-testing` são as mais usadas aqui). Referência de consulta, não
  dependência de código: nada do repo as importa em `go.mod`.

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
- Rust — **135 capabilities anunciadas** (auditoria de 2026-12-08 sobre o código); 114 são nomes v1 estritos dos 294 codecs do app pinado e 31 são markers
  sem rota de codec atribuível (o guarda `check-capability-routes.py` as deixa
  passar como host-only — entre elas há anunciadas sem produtor no host, como
  `queue-hold-v1`/`queue-window-v1`, contra a regra "não anunciar sem fonte"
  abaixo). Array em `crates/openbot-rpc/src/rpc.rs`, de 294 codecs v1 do app. Entraram em 2026-12-07 com teste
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
  capability anunciada tiver rota de codec sem handler.
  **Completude medida (2026-12-08)**: rotas presentes 526/749 (70,2%), codecs v1
  totalmente despachados 146/294 (49,7%) e cobertura útil estimada em ~50–55%
  descontando os ~140–150 pares honest-400. Os antigos "90% do uso diário /
  75% das telas" não tinham medição reproduzível e foram retirados; tabela por
  área no `README.md` ("Completion") e números em `docs/rust-vs-bun.md`.
- Rust — **escopo revertido em 2026-12-08 (Rust 100%)**: o dono mandou migrar tudo, inclusive
  o que o P2 de 2026-12-07 tinha recusado — **providers/MCP/skills admin (45 codecs) e host
  admin (30) estão implementados** (ROADMAP P2). Extras de
  task/thread e de rotina estão **fechados** (2026-12-07). Restam as áreas §5.6–§5.10
  (canais/push/voz, desktop/browser/protocolo, CRM/email/vault/workflows/credits/mailbox,
  segurança, release/docs), e parte delas **não tem produtor no host** (ex.: `queue-hold-v1`
  depende de restart de provider; `ui-blocks-v1` de tool calls do agente), então a
  resposta honesta é não anunciar até existir fonte. O alvo agora é 100% das 294 codecs.
  Em andamento: canais/conectores, push/live-activity, browser, voz live, desktop
  remoto, `/v1/direct|identity|me`, adapters de protocolo 4–8.
- Gate: `scripts/verify-headless.sh` verde no HEAD desta sessão com **238 testes**
  (na branch `deivinho/rust-100`, **403 marcadores** `#[test]`/`#[tokio::test]`
  medidos por grep em 2026-12-08; a master pré-split tinha 242);
  blocos: shell, painel, controller, host mode, build release, **clippy `-D warnings`**,
  guard de rotas por capability, `cargo test` (uma execução), **`cargo fmt --check`**,
  `smoke.sh`, `acp.sh`, `remote-e2e.sh` e, com `--fork`, overlay + gates Bun. `--fast` pula o remote-e2e para o loop interno; cada
  step imprime os segundos. O HEAD de referência é o último commit de `master`, à frente
  de `origin/master` até o dono autorizar o push.
- **Split em crates (branch `deivinho/rust-100`, PR #10, em correção 2026-12-08)**:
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
- Subagentes (frente Go, 2026-12-09): no PC, até **10 lanes simultâneas** com
  reposição de fila; cada lane roda `gofmt`, `go vet` e `go test` **focados na
  própria package** (`GOMAXPROCS=4`) e devolve o resultado. No celular o
  limite cai para 4 e a lane segue write-only (`GOMAXPROCS=2 taskset -c 0-3`,
  térmico). Lanes só criam arquivos novos com prefixo único e relatório em
  `docs/lanes/<prefixo>.md`; arquivos compartilhados (`daemon.go`,
  `turns.go`, `teamapi.go`, `routes.go`, `go.mod`) são do orquestrador, que
  faz a fiação (via “linhas do coordenador” da lane), o gate completo e o
  commit. O detalhe operacional vive em `.opencode/agents/go-orchestrator.md`
  e `.opencode/agents/go-lane.md`; o histórico antigo de subagentes Rust
  (`omniroute/subagent`, máx. 5) fica em `AGENTS.local.md` e não vale para Go.
- **Gate Go (frente Go):** comando único `scripts/go-gate.sh [--fast|--full]`
  (detecta PC/phone sozinho). `--fast` = `gofmt -l ./cmd ./internal` vazio +
  `go mod verify` + `go vet ./...` + `go test ./... -count=1`; `--full`
  acrescenta build do hostd, dump de capabilities (userData/workdir
  temporários) e a régua `scripts/go-capability-coverage.py`. Lane nunca
  roda o gate completo: só teste focado na própria package.
- **Estado Go medido (2026-12-12, storage-v1 incluído):** gate
  `./scripts/go-gate.sh --full` **verde**, **257** anunciadas sem conta
  (+1 bridge-only), p9 **124/135 (91,9%)**, p10 **179/196 (91,3%)**;
  **266** com conta signed-in (`TestAccountCapsProofSignedInDaemonAnnouncesFive`
  rodado no HEAD; o antigo "266" era artefato de contagem;
  `crm-v1`/`email-v1`/`email-drafts-v1` ficam unannounced por
  política). `storage-v1` implementado em 2026-12-12 (usage/delete-file/
  clear, admin para mutações; scanner local, sem internet) — libera a tela
  Armazenamento e a entrada Biblioteca no app. Faltam 14 no p10 com conta,
  classificadas por causa em
  [`docs/go-parity-inventory.md`](docs/go-parity-inventory.md) §0
  (3 bloqueadas sem produtor, 5 fora de escopo, 1 ELECTRON-ONLY,
  5 de mídia gated por vendor/env). `agent-publish-v1` anuncia signed-in
  mas segue PARTIAL (publish/unpublish honest 400 sem Publisher remoto).
  B12/B13 (2026-12-12): não-lido agora exclui os mesmos tipos/prefixos do
  contrato (`routine`, `routine_quiet_answer`, `plan`, marcadores etc.) e o
  host carimba prompts de rotina legados no boot
  (`RepairLegacyRoutinePrompts`, 6 linhas no aparelho); respostas quiet de
  rotina guardam só o texto final após a última tool call; um
  `tool_call_update` tardio não apaga mais a resposta (segmentos + só
  start/in-progress abrem segmento — `4d47e9e`). B1/B2 fechados no host (sinal `conversation-invalidated`
  pré-`turn-completed` + ordem de clear do Bun; reteste no
  virtual-display). Ports v0.88 no ar: `agent-thread-unread-v1`,
  `credits-hold-own-v1`, `queue-hold-sign-in-v1` (needles do classificador
  Bun). Fork sync v0.88.0 **promovido em 2026-12-12**:
  `headless-server-mode-0850` @ `5bf596b5ad` (a branch `sync/upstream-0.88`
  aponta para o mesmo commit). Go `google-apps-usage-v1` portado (preferência
  local + créditos via CentralAuth; tela Google Apps do app desbloqueada). Inventário 294: 196 DONE · 51 PARTIAL · 47 MISSING
  (+7 ELECTRON-ONLY); em escopo faltam só `agent-error-link-v1`
  (Antigravity-only), `openbot-credits-events-v1` (sem wallet),
  `usage-limit-event-v1` (gate subsystem) — todos bloqueados com spec.
- **Escopo decidido pelo dono:** sem gerador de imagem/vídeo agora (media
  gateway só com env/vendor), browser completo/sites/wallet/phone sender fora
  de escopo, **sem auto-update**, deploy manual no celular. Runbook e estado:
  [`docs/go-scope-and-phone-2026-12-09.md`](docs/go-scope-and-phone-2026-12-09.md).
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
- **Go host 0.3 (2026-12-12):** tag `v0.3-go` (`6c05cea`), release
  `openbot-go-hostd-v0.3-linux-{arm64,amd64}`, CI run `49011352198`
  verde; live `version=0.3` (sha `17944f039ce6`), 266 signed-in caps,
  `google-apps-usage-v1` anunciada. Backup em
  `/usr/local/bin/openbot-go-hostd.bak-v0.3-20261212155357`.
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
  `host/personality` (HA-1), `connectors/*` (routes-400-fix). Latência sob rajada: spawn de `sqlite3`
  por query (mitigado com busy-timeout; fix estrutural = conexão persistente).
- Endpoints locais sem WebRTC:
  `curl --unix-socket /run/openbot-headless/control.sock http://openbot/v1/{status,metrics,models,logs}`.

## Política de modelos e orquestração (OpenCode)

- **Agente principal deste repo:** `go-orchestrator`
  (`.opencode/agents/go-orchestrator.md`, `default_agent` do projeto) em
  `opencode-go/deepseek-v4.1-flash` — planeja, distribui lanes, compila,
  audita, corrige, commita e reporta. `deivicel` segue como agente global do
  device fora deste repo.
- **Subagente de lane:** `go-lane` (`.opencode/agents/go-lane.md`) em
  `opencode-go/muse-ember-1.1-free` — prompt versionado e adaptativo: no **PC**
  escreve, compila e testa focado na própria package (arquivos novos/prefixo
  único; sem editar arquivo compartilhado, sem commitar); no **celular** segue
  write-only (gofmt apenas). Relatório em `docs/lanes/<prefixo>.md` desde o
  início. `general` fica bloqueado para o `build`; `explore` segue read-only no
  mesmo modelo barato.
- **Fallback do lane:** não há fallback automático nativo no V2. Se o Ember
  bater cota/rate limit ou morrer, o orquestrador respawna o mesmo brief com
  `model: opencode-go/deepseek-v4.1-flash` (custo coberto) ou retoma o child
  pelo `sessionID`. O lane em fallback segue as mesmas regras.
- **Recuperação de contexto:** todo subagent devolve `sessionID`; o relatório
  em `docs/lanes/` é gravado no início e a cada marco. Transcript nativo:
  `opencode api get /api/session/<id>/context` (ou
  `/api/session/<id>/message?limit=200&order=asc`). Nunca descartar arquivos
  já escritos por lane cancelado.
- Fixado em [`opencode.jsonc`](opencode.jsonc) + `.opencode/agents/*.md`
  (config de projeto, sobrepõe a global). Ao criar agente/config com a sessão
  aberta: `opencode api post /api/location/reload`.
- Resultado observado: Ember entrega volume e documentação bons, mas erra
  aridade/constantes e tem ponto cego em nil tipado. No PC a própria lane roda
  o teste focado e corrige o que quebrou antes de devolver; DeepSeek audita o
  lote, roda o gate completo e corrige o que sobrar.
