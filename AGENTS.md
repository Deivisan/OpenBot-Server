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
scripts/verify-headless.sh --fork ~/Projetos/openbot
scripts/verify-headless.sh --with-agent      # opt-in: provider real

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

Testes destrutivos (stop/restart/SIGKILL/rede/reboot) só em instância isolada ou aparelho
reserva — receita em [`docs/test-gates/01-device-inventory.md`](docs/test-gates/01-device-inventory.md).
Na produção, só leitura. Nunca dois hosts no mesmo `control.sock`.

## Convenções

- Código, comentários, commits, issues e `docs/*.md` em **inglês**; interface do painel e
  mensagens ao usuário em **PT-BR** (com tabela `I18N` para EN). Espelhos PT/EN andam
  juntos (`README.md`/`README.pt-BR.md`, `docs/index.html`/`pt-br.html`).
- Commit atômico `tipo(escopo): resumo` (`feat`, `fix`, `docs`, `test`, `chore`).
- Nunca commitar segredo, chave, `userData`, `bun.lock` gerado à mão ou caminho pessoal em
  doc público.
- Status/JSON é contrato: campos novos são aditivos; não renomeie o que o painel lê.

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
  da rotina, dispara sem app conectado); há fila de mensagens (em memória), threads
  (renomear/apagar/estado de leitura/paginação), storage (uso/limpar/apagar/disco),
  métricas da máquina e fuso do host. **Completude: 80% do uso diário do app, 58%
  de todas as telas** — tabela por área no `README.md` ("Completion"). Falta: canal
  desktop, tasks/branches, providers/MCP admin, host admin (restart/update/limites/
  voz), canais/conectores, voz live e adapters de protocolo 4–8 (ver
  `rust/openbot-headlessd/README.md` e o placar em `docs/rust-vs-bun.md`).
- Controller: modelo não é mais forçado; status com `stale`/`remote_signal`/`remote_peers`/`loopback`;
  painel não pinta "Desligado" sem prova; `openbotctl` acha o host Rust no fallback.
- Aberto: P0 da ponte (backpressure, `resumed`, `permission_denied`/`desktop` fatais),
  Mobile Connect (`getMobileConnectHost: () => null`), paridade de capabilities
  (sidebar pins, context compaction sizes) e `module/bin/selftest.sh`.
  Filas em [`docs/audit-2026-12-06.md`](docs/audit-2026-12-06.md) §10 e issues #7/#8/#9.
