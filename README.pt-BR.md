# OpenBot Android Server

**Rode o host do [OpenBot](https://github.com/nightly-labs/openbot) como servidor headless no Android** — sem renderer de interface, sem Electron, sem tela. Bun + WebRTC dentro de um chroot Arch Linux, controlado por um módulo do **KernelSU Next**, com imagem de container para Docker/Podman e caminho nativo no Termux.

> Estado: **0.2.0** — primeira release pública. Testado de ponta a ponta em um celular real (veja [Configuração testada](#configuração-testada)).


[![Release](https://img.shields.io/github/v/release/Deivisan/openbot-android-server?color=a855f7&label=release)](https://github.com/Deivisan/openbot-android-server/releases/latest)
[![License](https://img.shields.io/badge/license-MIT-ec4899)](LICENSE)
[![Android](https://img.shields.io/badge/android-arm64-34d399)](https://github.com/Deivisan/openbot-android-server)
[![KernelSU Next](https://img.shields.io/badge/KernelSU-Next%20v3.4.2-a855f7)](https://github.com/KernelSU-Next/KernelSU-Next)
[![Landing page](https://img.shields.io/badge/landing-live-22d3ee)](https://deivisan.github.io/openbot-android-server/)

**[ Landing page (EN)](https://deivisan.github.io/openbot-android-server/) · [(PT-BR)](https://deivisan.github.io/openbot-android-server/pt-br.html) · [Docs](docs/architecture.md)**

---

## Por quê

O OpenBot original sempre carrega o renderer do desktop (`loadRenderer` → `window.loadURL`), mesmo quando o host roda numa máquina onde ninguém vê janela. Num celular isso queima RAM, GPU e bateria à toa — e não existe "modo servidor" oficial.

Este repositório é uma implementação independente desse modo que faltava:

- **`bun/`** — `openbot-headless`, controlador de ciclo de vida do host (start/stop/restart/status/metrics/logs, saída JSON).
- **`module/`** — módulo KernelSU Next que transforma o controlador num painel de um toque com métricas ao vivo, dentro da WebUI do KernelSU.
- **`container/`** — Dockerfile + compose (Docker **e** Podman) para rodar o mesmo host num PC/servidor.
- **`termux/`** — instalação nativa no Termux (sem root, sem chroot) para quem não quer nem um nem outro.

Não é um fork do OpenBot: roda o `packages/server-headless` do upstream (ou do seu fork) e acrescenta o ciclo de vida, a integração com o Android e a interface em volta.

## Recursos

**Painel (WebUI do KernelSU)**

- Cartão de energia com **Ligar/Desligar** (confirmação ao desligar): a ação responde em **~30 ms** e roda em segundo plano, enquanto o painel mostra cada etapa observada (parando → subindo → online, com segundos).
- Ao vivo: RAM do aparelho (usado/total/livre/%), RSS da árvore do host, CPU em **0–100 %** do total de núcleos, carga, threads, swap, bateria, temperatura, núcleos.
- Conta: email, servidor, estado remoto e última mensagem do Signal.
- **Reiniciar**, **Logs** (host + módulo, decodificados) e **Auto: on/off** (sobe no boot).
- Primeiro frame com os últimos valores conhecidos — a página nunca abre vazia.
- Latência real do status no rodapé.

**Ciclo de vida**

- Marcador `manual-stop`: desligar pelo painel sobrevive a reboot e login.
- Watchdog: ressuscita o host em ~60 s se ele cair, nunca contra desligamento manual ou `Auto: off`, e nunca em corrida com um start em andamento.
- Log do host em append com rotação, e `host saiu rc=N` quando o host morre sozinho.

## Requisitos

| Peça | Precisa de |
|---|---|
| Módulo | KernelSU Next com root funcionando, Android 12+ |
| Controlador | chroot Arch Linux ARM em `/data/arch` (módulo `ArchLinux`), runtime `bun` |
| Host | um checkout com `packages/server-headless` (upstream `nightly-labs/openbot` ou seu fork) |
| Container | Docker ou Podman (x86-64 ou arm64) |
| Termux | Termux + `bun` (sem root) |

## Instalação

### 1. Módulo KernelSU (recomendado no celular)

```sh
zip -r OpenBot-Android-Server.zip module/*
# instale o zip em KernelSU → Módulos → Instalar e reinicie
```

O módulo espera o controlador dentro do chroot:

```sh
# dentro do chroot Arch, como root
sh bun/install.sh
openbot-headless status --json
```

Abra o painel com `sh /data/adb/modules/OpenBot/bin/openui.sh` (ou pelo cartão do módulo).

### 2. Container (Docker / Podman)

```sh
cd container
docker build -t openbot-android-server .     # ou: podman build
docker compose up -d                          # ou: podman-compose up -d
```

A imagem clona o OpenBot no build (`OPENBOT_REPO`, `OPENBOT_REF`) e roda
`packages/server-headless/src/main.ts` como usuário não-root, com `/data` como
volume de userData e o control socket em `/run/openbot-headless`.

### 3. Termux (sem root)

```sh
pkg install bun git
sh termux/install.sh
~/.local/bin/openbot-headless start
```

O unit do `termux-services` está em [`termux/README.md`](termux/README.md).

## Configuração

`/etc/openbot-headless.conf` (chroot) ou variáveis de ambiente — veja
[`bun/openbot-headless.conf.example`](bun/openbot-headless.conf.example).

| Variável | Padrão | Significado |
|---|---|---|
| `OPENBOT_HEADLESS_WORKDIR` | `/opt/openbot` | árvore com `packages/server-headless` |
| `OPENBOT_HEADLESS_BUN` | runtime pinado pelo OpenBot, depois `bun` no `PATH` | binário Bun |
| `OPENBOT_HEADLESS_MODEL` | `opencode/deepseek-v4.1-flash-free` | modelo padrão |
| `OPENBOT_HEADLESS_USER_DATA` | `~/.config/OpenBot` | diretório de userData |
| `OPENBOT_PERSIST_DIR` | `/data/adb/openbot` | estado (manual-stop, autostart, logs) |
| `OPENBOT_HEADLESS_START_TIMEOUT` | `45` | segundos esperando a control socket |

## Medições (aparelho real)

| Métrica | Valor |
|---|---|
| Start a frio → control socket online | 6–9 s |
| Resposta de ação no painel (`--bg`) | **31 ms** |
| `status` (chroot) | 0,17 s · via bridge do KernelSU 0,19–0,30 s |
| RSS da árvore do host (bun + ACP + MCP) | 700–880 MB, oscilando |
| CPU do host, ocioso | 0,1–0,5 % dos 8 núcleos |
| Estabilidade de memória em 3 min (amostra 30 s) | RSS 702–883 MB, threads 21–23, fds 32–41 → **sem vazamento** |
| RAM livre do aparelho após liberar cache | 423 MB → 2,85 GB |
| Swap usado depois | 4,86 GB → 2,47 GB |

Números e método completos: [`docs/measured.md`](docs/measured.md).

### Configuração testada

| | |
|---|---|
| Celular | **POCO X7 Pro 5G** (`2412DPC0AG`, codename `rodin`) |
| SoC / RAM | MediaTek Dimensity 8400-Ultra, 8 núcleos · 12 GB LPDDR5X (10,6 GiB visíveis) · 480 GB |
| Android | 17 (HyperOS 3.0), SELinux enforcing |
| Root | **KernelSU Next v3.4.2** (`com.rifsxd.ksunext`) |
| Runtime | chroot Arch Linux ARM em `/data/arch`, Bun 1.4.5 |
| Versões | módulo **0.2.0** · controlador **0.2.0** · host OpenBot **0.0.3-headless** · runtime opencode 2.4.3 |

## Limites conhecidos (por design)

- **Sem navegador.** `browser-control` / `browser-view` não existem no host headless: não há renderer nem tela remota. Tudo que exige página visível não funciona — é intencional, não é bug.
- **Sem interface de desktop.** O painel é a WebUI do KernelSU; não há janela.
- **Conectores** (WhatsApp/Telegram/Discord), MCP e storage/attachments são trabalho em andamento do upstream; este repositório não os adiciona.
- **A tela do celular não é espelhada.** Use o app mobile para falar com o host.
- O módulo exige solução de root real; os caminhos de container e Termux não.

## Créditos

- **OpenBot** — o app e o pacote `server-headless`, do [nightly-labs/openbot](https://github.com/nightly-labs/openbot). Este projeto apenas o conduz.
- **KernelSU Next** — a bridge da WebUI (`ksu.exec`) e o framework de módulos.
- **Arch Linux ARM** — o chroot.
- Ideia, implementação e testes: **DeiviCel** ([@Deivisan](https://github.com/Deivisan)).

Sem vínculo com os mantenedores do OpenBot.

## Licença

MIT — veja [LICENSE](LICENSE). O OpenBot upstream mantém a licença dele.
