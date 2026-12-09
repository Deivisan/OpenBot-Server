# OpenBot Android Server

**Transforme o celular no servidor do OpenBot — com host 100% Rust.** O bot roda *no aparelho*,
com o acesso que você decidir dar; você fala com ele pelo app oficial do Android — e, se quiser
um desktop, o desktop se conecta ao celular. O painel do KernelSU é **uma superfície de
controle a mais**, não o produto.

<p align="center">
  <img src="docs/assets/openbot-icon.png" alt="OpenBot" width="96">
</p>

[![Release](https://img.shields.io/github/v/release/Deivisan/OpenBot-Server?color=a855f7&label=release)](https://github.com/Deivisan/OpenBot-Server/releases/latest)
[![Licença](https://img.shields.io/badge/license-MIT-ec4899)](LICENSE)
[![Android](https://img.shields.io/badge/android-arm64-34d399)](https://github.com/Deivisan/OpenBot-Server)
[![Host](https://img.shields.io/badge/host-100%25%20Rust-f97316)](rust/openbot-headlessd)
[![Root](https://img.shields.io/badge/root-opcional%20%C2%B7%20qualquer%20gerenciador-a855f7)](docs/access-and-control.md)
[![Landing](https://img.shields.io/badge/landing-live-22d3ee)](https://deivisan.github.io/OpenBot-Server/)

**Release mais recente: [OpenBot headless Bun 0.1](https://github.com/Deivisan/OpenBot-Server/releases/tag/v0.1.0-bun)** (2026-12-08) — wave2 consolidada no host Bun, pin do fork `5221b9a222`.

**[Landing (PT-BR)](https://deivisan.github.io/OpenBot-Server/pt-br.html) · [(EN)](https://deivisan.github.io/OpenBot-Server/) · [Arquitetura](docs/architecture.md) · [Acesso e controle](docs/access-and-control.md) · [Medições](docs/measured.md) · [Bun × Rust](docs/rust-vs-bun.md) · [Contribuindo](CONTRIBUTING.md) · [Segurança](SECURITY.md)**

**Estado: 85% do uso diário do app é atendido por este host, 63% de todas as telas.**
O detalhamento está em [Completude](#completude) — atualizado a cada release.

---

## A ideia

O OpenBot sempre carrega o renderer de interface, mesmo numa máquina que ninguém olha. Tire
isso e o celular vira um **servidor** excelente: está sempre ligado, sempre online — e já *é*
a coisa que você quer que o bot controle.

```
        celular = servidor                          clientes
  ┌──────────────────────────────────┐      ┌────────────────────────┐
  │  host OpenBot (Rust + WebRTC)    │◄────►│ app oficial no celular  │
  │   ├─ runtime do agente (ACP)     │      │ app desktop             │
  │   ├─ control socket (HTTP/JSON)  │◄────►│ outro celular / navegador│
  │   └─ ferramentas: shell, intents │      │ CLI / seu próprio cliente│
  │                                  │      └────────────────────────┘
  │  acesso: root total · limitado · nenhum
  └──────────────────────────────────┘
```

- **O celular é o host.** Os clientes se conectam *a ele* — inclusive o app oficial rodando no
  mesmo aparelho, e um desktop quando você está longe.
- **O bot age no sistema**, dentro do acesso que você conceder: abrir apps, disparar intents,
  ler estado, rodar comandos. Com root total ele faz o que um shell root faz; sem root, ele é
  um app comum.
- **O painel é opcional.** A WebUI do KernelSU é só um adaptador para ligar/desligar/
  reiniciar/status/logs. Um shell, o botão "Ação" do KernelSU, um healthcheck de container ou
  seu próprio cliente fazem o mesmo pelo mesmo CLI/socket.

## Níveis de acesso — você escolhe

Nada aqui obriga root, e nada obriga "sem root".

| Nível | Como | O que o bot alcança |
|---|---|---|
| **Sistema total** | qualquer root: KernelSU, KernelSU Next, Magisk, APatch ou o que der shell uid 0 | tudo que um shell root faz: `am`, `input`, `screencap`, `dumpsys`, arquivos, serviços, reboot |
| **Controlado** | shell de ADB / depuração sem fio (uid 2000), pontes tipo Shizuku, ou root atrás de uma allow-list | controle do aparelho sem root total: intents, input, captura de tela, app ops; sem `/data` de outros apps |
| **Isolado** | Termux sem root | só os próprios arquivos, APIs do Termux (notificação, clipboard, sensores), rede |
| **Container** | Docker / Podman | só os volumes que você montar; nenhum acesso ao aparelho |

Detalhes e a matriz completa de capacidades: [`docs/access-and-control.md`](docs/access-and-control.md).

## O host é 100% Rust

Este repositório entrega **um** host, em Rust: [`rust/openbot-headlessd`](rust/openbot-headlessd).
É ele que pareia com o app, faz streaming do chat, move anexos e responde ao painel. Não há
runtime Bun no caminho do servidor.

| | Este host |
|---|---|
| Binário / RSS | **1,2 MB estático · ~5 MB ocioso** (o agente é a parte cara) |
| Transporte | websocket Signal → WebRTC answerer → auth Ed25519 → canais `rpc` / `events` / `files` |
| RPC | a superfície `http.request` do app, despachada em `src/rpc.rs` |
| Controle | unix socket + `openbot-headless start\|stop\|restart\|status --json` |
| Agente | o processo externo `opencode acp` — o agente é upstream, o host é nosso |
| Verificado por | `scripts/verify-headless.sh` (build, testes unitários, contrato, ACP, e2e remoto offline) |

O host Bun do fork [`Deivisan/openbot`](https://github.com/Deivisan/openbot) (branch
`headless-server-mode-0850`) é **dependência pinada**: é a referência de protocolo contra a qual
este host foi escrito e o caminho de rollback (`openbot-host-mode bun`), não um segundo produto.
A regra do overlay é checada por `scripts/check-host-sync.sh` — ele só pode adicionar arquivos.

## Completude

As porcentagens são a fatia da superfície do app que este host responde hoje. "Uso diário"
pesa o que a pessoa realmente faz (parear, conversar, anexar, buscar, gerenciar agentes);
"todas as telas" trata cada tela de ajuste/admin como igual. O número duro por trás delas:
**82 capabilities anunciadas em `GET /v1/compatibility`** (73 antes da leva de chat/UI de
2026-12-07), e uma capability só é anunciada quando todas as rotas dela existem. Auditoria
rota-a-rota em 2026-12-07 fechou as últimas capabilities anunciadas com rota faltando
(páginas de `agent-memories-v1`, models do `agent-fast-mode-v1`) e deixou
**nenhuma capability anunciada sem rota**; a cobertura, o que resta em escopo e as
capabilities sem produtor estão no
[`ROADMAP.md`](ROADMAP.md#p15--capability-coverage-and-producers-audited-2026-12-07).

| Área | Pronto |
|---|---|
| Transporte — Signal, WebRTC, auth Ed25519, RPC, `events`, `files` | 90% |
| Chat do dia a dia — histórico/paginação, streaming, parar, retry, lido, fila | 95% |
| Anexos — upload 100 MiB, download em chunks, preview, apagar | 85% |
| Agentes — criar/editar/apagar, modelo, memórias, rotinas + agendador, pins, threads, pastas, session settings, limites | 94% |
| Sidebar e estado de UI — pastas, pins, cores, agentes ocultos, níveis de notificação | 100% |
| Busca, reações, apagar mensagem, mensagens fixadas, "novo chat" | 99% |
| Threads / tarefas / fila — branches, paginação de arquivadas, tarefa iniciar/enviar/parar/fechar, fila→tarefa | 74% |
| Config do servidor — uso, métricas da máquina, fuso, armazenamento, cache/compactação, processos em background | 62% |
| Canais, voz, navegador, desktop remoto | 5% |
| **Geral — uso diário** | **85%** |
| **Geral — todas as telas do app** | **63%** |

O que falta está em [O que ainda não funciona](#o-que-ainda-não-funciona); uma capability só é
anunciada em `GET /v1/compatibility` quando a rota por trás existe, então o app esconde o que
este host não faz em vez de falhar na cara do usuário.

## Adaptadores — escolha qualquer um, misture

O projeto é deliberadamente um conjunto de peças pequenas com contratos estreitos, para nada
ficar preso:

| Peça | Contrato | Opções |
|---|---|---|
| **Runtime** | `openbot-headless start\|stop\|restart\|status --json` | chroot Arch, chroot de qualquer distro, Termux, container, desktop |
| **Root** | um shell com algum uid | qualquer gerenciador, shell de ADB, ou nenhum |
| **Superfície de controle** | `openbotctl … --json` | painel WebUI do KernelSU, botão de ação, shell, control socket, seu cliente |
| **Host** | unix socket + `/v1/status` JSON + o protocolo do app | o host Rust deste repo (o fork Bun fica como referência/rollback) |
| **Modelo** | config de provider do agente | qualquer provider/modelo |
| **Clientes** | protocolo OpenBot (v9/v10) | app oficial, app desktop, outro celular, CLI |

Rodando mais de um bot: dê a cada instância config (`OPENBOT_HEADLESS_CONFIG`), runtime dir e
userData próprios — eles não compartilham estado.

## Idioma

Duas regras, uma por público:

- **A interface é PT-BR.** O painel abre em português e tem um seletor **EN** no rodapé
  (`OPENBOT_CONFIG.lang` → escolha salva → idioma do navegador → pt-BR). `module.prop`, os
  toasts e as linhas de log que o usuário lê também são em português.
- **Tudo que é publicado é em inglês.** Código, comentários, mensagens de commit, issues, pull
  requests, release notes, `CHANGELOG.md` e as páginas `docs/*.md`. Os espelhos andam juntos:
  [`README.pt-BR.md`](README.pt-BR.md), [`docs/pt-br.html`](docs/pt-br.html),
  [`module/README.pt-BR.md`](module/README.pt-BR.md).

Toda string nova de interface nasce com tradução em inglês na tabela `I18N` do painel.

## Instalação (escolha uma)

### A. Celular como servidor, com painel

```sh
# dentro do chroot/distro que você usa (como root)
git clone https://github.com/Deivisan/OpenBot-Server
cd OpenBot-Server && sh bun/install.sh

# o módulo KernelSU (gere o zip de dentro de module/, para o module.prop ficar na raiz do zip)
(cd module && zip -r ../OpenBot-Android-Server.zip . -x '.*')
# instale o zip, reinicie e abra o painel:
sh /data/adb/modules/OpenBot/bin/openui.sh
```

O módulo não exige uma versão específica de KernelSU — precisa de um gerenciador que rode
scripts de módulo e (para o painel) da ponte WebUI no estilo KernelSU. Sem essa ponte o painel
simplesmente não aparece; o resto continua funcionando pelo shell.

### B. Celular como servidor, sem painel

```sh
sh bun/install.sh          # dentro do chroot
openbot-headless start
openbot-headless status --json
openbot-host-mode rust     # o host Rust é o servidor
```

### C. Container (Docker / Podman)

```sh
cd container && docker compose up -d      # ou podman-compose up -d
```

### D. Termux, sem root

```sh
pkg install bun git && sh termux/install.sh
openbot-headless start
```

## Configuração

`/etc/openbot-headless.conf` ou ambiente — veja
[`bun/openbot-headless.conf.example`](bun/openbot-headless.conf.example). Tudo tem default:
workdir, runtime dir, userData, state dir, modelo, timeouts, caminho de log e até o binário
(qualquer executável que fale o mesmo contrato de CLI/socket pode substituí-lo).

## Medições em aparelho real

| Métrica | Valor |
|---|---|
| Resposta a uma ação do painel | **31 ms** |
| Start frio → control socket | 6–9 s (morno 1–3 s) |
| `status` | 0,17 s no chroot · 0,19–0,30 s pela ponte WebUI |
| RSS do host Rust (ocioso) | **~5 MB** (host Bun: 237 MB) |
| RSS da árvore (com o agente) | 686–883 MB, oscilando, sem vazamento (threads 21→13, fds 32–41→32) |
| CPU ociosa | 0,1–0,5 % de 8 núcleos |
| RAM livre no aparelho | 423 MB → 2,85 GB depois de liberar caches |

Testado em: **POCO X7 Pro 5G** (`2412DPC0AG`, `rodin`) · Dimensity 8400-Ultra · 12 GB ·
Android 17 · KernelSU Next · chroot Arch Linux ARM · Bun 1.4.5. Outros roots/runtimes devem
funcionar igual — os contratos são shell + socket, nada específico de fabricante.

## O que ainda não funciona

Lista honesta; cada item é rota ou canal ausente, não bug. A fila priorizada, com as rotas
e o esforço de cada item, está em [ROADMAP.md](ROADMAP.md).

- **Desktop remoto / canal `desktop`** — host headless não tem tela para compartilhar, e a
  capability não é anunciada, então o app esconde a tela.
- **Controle de navegador** — o host expõe lista de abas vazia e não anuncia `browser-control`.
- **Respostas e arquivos em thread** — renomear/apagar/estado de leitura/paginação,
  branches, tarefa iniciar/enviar/parar/fechar/reabrir e fila→tarefa existem; respostas em
  thread, iniciar/enviar com arquivos, requests entre agentes e waits não.
- **Extras de rotina e miúdos de chat** — flows/results/run-command de rotina, regras de
  notificação, detalhes de UI da fila e plan cards ainda faltam.
- **Providers/MCP/skills admin e reiniciar/atualizar/aparência do host — fora de escopo por
  decisão.** O backend é o `opencode`, cujo próprio config é a fonte de verdade e onde as
  chaves ficam, e o aparelho é gerenciado pelo painel, `openbotctl` e o updater do módulo.
  Essas telas ficam escondidas; ~183 dos 248 codecs que este host não serve estão fora de
  escopo por isso e pelos motivos enterprise abaixo.
- **Voz (live) e side questions** — não implementados.
- **Adaptadores de protocolo 4–8** — pares abaixo do protocolo 9 recebem
  `client_update_required` (426) por decisão de produto; não há down-conversion.
- **Nenhum renderer de desktop no host.** Sem janela Electron, sem view de navegador. É
  exatamente o ponto: o host é servidor.
- *Automação* do aparelho é diferente de *renderer*: com root ou shell de ADB o bot ainda abre
  apps, envia input e captura tela — veja
  [`docs/access-and-control.md`](docs/access-and-control.md).

## Créditos e arte

- **OpenBot** — o app, o agente e o `server-headless` — [nightly-labs/openbot](https://github.com/nightly-labs/openbot).
  O nome, ícone, wordmark e a arte em `docs/assets/` são deles (arte oficial, usada para
  identificar o projeto que este repositório serve).
- **KernelSU / KernelSU Next** — framework de módulo e a ponte WebUI (`ksu.exec`).
- **Arch Linux ARM**, **Rust**, **Bun**, **Docker/Podman**, **Termux** — os runtimes.
- Implementação e testes: **DeiviCel** ([@Deivisan](https://github.com/Deivisan)).

Sem vínculo com os mantenedores do OpenBot.

## Licença

MIT — veja [LICENSE](LICENSE). O OpenBot upstream mantém a própria licença; a arte oficial é
usada para identificação, não é relicenciada.
