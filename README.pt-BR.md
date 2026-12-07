# OpenBot Android Server

**Transforme o celular no servidor do OpenBot.** O bot roda *no aparelho*, com o acesso que
você decidir dar; você fala com ele pelo app oficial do Android — e, se quiser um desktop, o
desktop se conecta ao celular. O painel do KernelSU é **uma superfície de controle a mais**,
não o produto.

<p align="center">
  <img src="docs/assets/openbot-icon.png" alt="OpenBot" width="96">
</p>

[![Release](https://img.shields.io/github/v/release/Deivisan/OpenBot-Server?color=a855f7&label=release)](https://github.com/Deivisan/OpenBot-Server/releases/latest)
[![Licença](https://img.shields.io/badge/license-MIT-ec4899)](LICENSE)
[![Android](https://img.shields.io/badge/android-arm64-34d399)](https://github.com/Deivisan/OpenBot-Server)
[![Root](https://img.shields.io/badge/root-opcional%20%C2%B7%20qualquer%20gerenciador-a855f7)](docs/access-and-control.md)
[![Landing](https://img.shields.io/badge/landing-live-22d3ee)](https://deivisan.github.io/OpenBot-Server/)

**[Landing (PT-BR)](https://deivisan.github.io/OpenBot-Server/pt-br.html) · [(EN)](https://deivisan.github.io/OpenBot-Server/) · [Arquitetura](docs/architecture.md) · [Acesso e controle](docs/access-and-control.md) · [Medições](docs/measured.md) · [Bun × Rust](docs/rust-vs-bun.md) · [Contribuindo](CONTRIBUTING.md) · [Segurança](SECURITY.md)**

---

## A ideia

O OpenBot sempre carrega o renderer de interface, mesmo numa máquina que ninguém olha. Tire
isso e o celular vira um **servidor** excelente: está sempre ligado, sempre online — e já *é*
a coisa que você quer que o bot controle.

```
        celular = servidor                          clientes
  ┌──────────────────────────────────┐      ┌────────────────────────┐
  │  host OpenBot (Bun + WebRTC)     │◄────►│ app oficial no celular  │
  │   ├─ runtime do agente           │      │ app desktop             │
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

## Adaptadores — escolha qualquer um, misture

O projeto é um conjunto de peças pequenas com contratos estreitos, para não travar nada:

| Peça | Contrato | Opções |
|---|---|---|
| **Runtime** | `openbot-headless start\|stop\|restart\|status --json` | chroot Arch, qualquer distro, Termux, container, desktop |
| **Root** | um shell com algum uid | qualquer gerenciador, shell ADB, ou nenhum |
| **Superfície de controle** | `openbotctl … --json` | painel WebUI, botão Ação do KernelSU, shell, control socket, seu cliente |
| **Host** | unix socket + `/v1/status` JSON | OpenBot upstream, seu fork, um host futuro em Rust |
| **Modelo** | config do host | qualquer provider/modelo |
| **Clientes** | protocolo OpenBot | app oficial, app desktop, outro celular, CLI |

Vários bots ao mesmo tempo: cada instância com seu próprio config
(`OPENBOT_HEADLESS_CONFIG`), runtime dir e userData — não compartilham estado.

## Base do host

Duas implementações saem juntas e nenhuma é fallback da outra: mudança que só funciona em
uma delas não está pronta.

| | Host Bun | Host Rust |
|---|---|---|
| Serve | o app Android e o cliente desktop (team API, WebRTC, SQLite, ACP) | o painel, o `openbotctl` e o chat/CLI local |
| Pegada | ~237 MB para o host | ~1 MB ocioso |
| Troca | `openbot-host-mode bun` | `openbot-host-mode rust` |

O host Bun vive no fork [`Deivisan/openbot`](https://github.com/Deivisan/openbot),
branch `headless-server-mode-0850`, sincronizado com o `upstream/main` em 2026-12-07 (94
commits depois da v0.85.0). Ele reporta `0.0.4-headless`; em execução não existe processo
Electron — só Bun, o provider ACP e as ferramentas do agente.

O host Rust vive em [`rust/openbot-headlessd`](rust/openbot-headlessd): mesmo control
socket e contrato de CLI, 5 MB em vez de 237 MB, agente intacto. Fala `/v1/status`,
`/v1/health`, `/v1/metrics`, `/v1/models`, `/v1/model`, `/v1/chat` e `/v1/logs`; WebRTC e
team API ficam do lado Bun por design (ver [`docs/rust-vs-bun.md`](docs/rust-vs-bun.md)).

Todo release roda `scripts/verify-headless.sh` contra os dois — ver
[`docs/RELEASES.md`](docs/RELEASES.md) e [`docs/REPOS.md`](docs/REPOS.md) para saber qual repo é dono do quê.

## Idioma

Duas regras, uma por público:

- **A interface é PT-BR.** O painel abre em português e tem o seletor **EN** no rodapé
  (`OPENBOT_CONFIG.lang` → escolha salva → idioma do navegador → pt-BR). `module.prop`,
  os toasts e as linhas de log que o usuário lê também são em português.
- **Tudo que é publicado é em inglês.** Código, comentários, mensagens de commit, issues,
  pull requests, notas de release, `CHANGELOG.md` e as páginas `docs/*.md`. Os documentos
  espelhados andam juntos: [`README.md`](README.md), [`docs/index.html`](docs/index.html),
  [`module/README.md`](module/README.md).

Toda string nova de interface nasce com a tradução em inglês na tabela `I18N` do painel.

## Instalação (escolha um)

### A. Celular como servidor, com painel

```sh
# dentro do chroot/distro que você usa (como root)
git clone https://github.com/Deivisan/OpenBot-Server
cd OpenBot-Server && sh bun/install.sh

# módulo KernelSU (gere o zip por dentro de module/, para o module.prop ficar na raiz do zip)
(cd module && zip -r ../OpenBot-Android-Server.zip . -x '.*')
# instale o zip, reinicie e abra o painel:
sh /data/adb/modules/OpenBot/bin/openui.sh
```

O módulo **não exige versão específica** de KernelSU: precisa de um gerenciador de root que
rode scripts de módulo e (para o painel) da bridge WebUI no estilo KernelSU. Sem essa bridge o
painel simplesmente não existe — e todo o resto continua funcionando pelo shell.

### B. Celular como servidor, sem painel

```sh
sh bun/install.sh          # dentro do chroot
openbot-headless start
openbot-headless status --json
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

`/etc/openbot-headless.conf` ou variáveis de ambiente — veja
[`bun/openbot-headless.conf.example`](bun/openbot-headless.conf.example). Tudo é padrão:
workdir, runtime dir, userData, state dir, modelo, timeouts, caminho do log e até o binário
(qualquer executável que fale o mesmo contrato de CLI/socket substitui o Bun).

## Medido em aparelho real

| Métrica | Valor |
|---|---|
| Resposta de uma ação no painel | **31 ms** |
| Start a frio → control socket | 6–9 s (a quente 1–3 s) |
| `status` | 0,17 s no chroot · 0,19–0,30 s pela bridge da WebUI |
| RSS da árvore do host | 686–883 MB, oscilando, sem vazamento (threads 21→13, fds 32–41→32) |
| CPU ociosa | 0,1–0,5 % dos 8 núcleos |
| RAM livre do aparelho | 423 MB → 2,85 GB depois de liberar cache |

Testado em: **POCO X7 Pro 5G** (`2412DPC0AG`, `rodin`) · Dimensity 8400-Ultra · 12 GB ·
Android 17 · KernelSU Next · chroot Arch Linux ARM · Bun 1.4.5. Outros roots/runtimes devem
Funcionar igual — os contratos são shell + socket, nada proprietário.

## O que **não** funciona (por design)

- **Sem renderer de desktop no host.** Sem janela Electron, sem browser view, sem espelhar a
  interface de um desktop. É o ponto do projeto: o host é servidor.
- **Ferramentas de navegador** (`browser-control`, `browser-view`) não existem no host headless.
- Automação do *aparelho* é outra coisa: com root ou shell ADB o bot ainda abre apps, envia
  toques e tira capturas de tela. Isso funciona e está em
  [`docs/access-and-control.md`](docs/access-and-control.md).
- Conectores (WhatsApp/Telegram/Discord), MCP, storage e voz são trabalho em andamento do
  upstream; este repositório não finge nada disso.

## Créditos e arte

- **OpenBot** — app, agente e `server-headless` — [nightly-labs/openbot](https://github.com/nightly-labs/openbot).
  O nome, o ícone, o wordmark e a arte do app em `docs/assets/` são deles (arte oficial, usada
  para identificar o projeto que este repositório serve).
- **KernelSU / KernelSU Next** — framework de módulos e a bridge da WebUI (`ksu.exec`).
- **Arch Linux ARM**, **Bun**, **Docker/Podman**, **Termux** — os runtimes.
- Implementação e testes: **DeiviCel** ([@Deivisan](https://github.com/Deivisan)).

Sem vínculo com os mantenedores do OpenBot.

## Licença

MIT — veja [LICENSE](LICENSE). O OpenBot upstream mantém a licença dele; a arte oficial é usada
para identificação, não é relicenciada.
