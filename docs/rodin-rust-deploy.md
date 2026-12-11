# Host Rust no rodin — implantação de 2026-12-06

> **Snapshot — not a living document.** 2026-12-06 device deploy record (binary 0.0.4 then; current source is 0.0.5). Statements here were true
> (or believed) at that date/commit and may be superseded. Current state:
> [`README.md`](README.md) index in `docs/` (living vs snapshot), root
> `README.md`, `ROADMAP.md`, `CHANGELOG.md` Unreleased.


Registro do que foi instalado e medido no POCO X7 Pro (`rodin`, Infinity X 4.3,
Android 17/SDK 37, KSU-Next 3.4.2, chroot Arch em `/data/arch`).

## O que está rodando

| Item | Caminho / valor |
|---|---|
| Binário | `/usr/local/bin/openbot-headlessd` (aarch64 musl, estático, 1,2 MB) |
| Versão | `0.0.4` / `0.0.4-headless` |
| Controlador | `/usr/local/bin/openbot-headless` (bun, atualizado — respeita `HOST_BIN`) |
| Config | `/etc/openbot-headless.conf` (backup em `.bak-20261206`) |
| Socket | `/run/openbot-headless/control.sock` |
| Agente ACP | `/var/lib/openbot/.bun/bin/opencode` v2.4.5 (`@opencode/cli`, postinstall liberado com `bun pm -g trust`) |
| Workdir | `/var/lib/openbot/Projetos` (repos dos bots) |
| userData | `/var/lib/openbot/.config/OpenBot` |
| Boot | `/data/adb/service.d/96-openbot.sh` (espera `sys.boot_completed` + 10 s, entra pelo `arch-enter -c`) |

```
OPENBOT_HEADLESS_HOST_BIN=/usr/local/bin/openbot-headlessd
OPENBOT_HEADLESS_HOST_MATCH=openbot-headlessd
OPENBOT_HEADLESS_WORKDIR=/var/lib/openbot/Projetos
OPENBOT_HEADLESS_ACP_BIN=/var/lib/openbot/.bun/bin/opencode
OPENBOT_HEADLESS_USER_DATA=/var/lib/openbot/.config/OpenBot
OPENBOT_HEADLESS_MODEL=nvidia/nvidia/nemotron-3.5-lightning-30b-a3b
```

## Medido no aparelho

| Métrica | Valor |
|---|---|
| `start` → online | **1 s** |
| RSS do daemon | **1,7 MB** (`rss_mb=1` no status do host) |
| Árvore com o agente | **396 MB** (opencode 130 MB + opencode.exe 274 MB) |
| Modelos listados | 468 |
| `agent_state` | `ready`, `config_loaded=1` |
| Chat real | `"Diga somente: host ok"` → `host ok` em **2,0 s** |
| `smoke.sh` no PC | 22/22 PASS |

## Duas armadilhas encontradas

1. **ID de modelo tem o prefixo do provider duas vezes** no catálogo ACP:
   `nvidia/nvidia/nemotron-3.5-lightning-30b-a3b`, não `nvidia/nemotron-...`.
   Com o ID curto o opencode responde `Model unavailable`; o `/v1/chat` devolve
   `Authentication required: provider authentication required` (mensagem enganosa).
   Listar sempre em `/v1/models` e usar o `modelId` literal.
2. **Controlador antigo no aparelho** (5 dez 21:04) não lia `HOST_BIN` e caía em
   `árvore do host ausente`. Atualizado a partir de `bun/openbot-headless` do repo.

## Bots restaurados

`/var/lib/openbot/OpenBot/Agents` — 13 agentes intactos (Estafeta, Mecânico,
Banco API, Dev, Comandante Droid, DeiviWork, Downloader, Zelador, Voz + 4 sem
`AGENTS.md`), 16 skills em `.agents/skills`.

## Repos clonados em `/var/lib/openbot/Projetos` (836 MB + kernel)

`Android`, `Banco-Api`, `DeiviArch`, `DeiviBot`, `DeiviHome`, `DeiviWork`,
`DevSan-Zsh`, `LinuxSubsystemOnAndroid`, `NetHunTech`, `OLX-MCP`, `Painel-TI`,
`Pirate-Scraper`, `Prompts`, `localllm`, `openbot`, `OpenBot-Server`
(+ `EVONIX-Kernel` em clone raso, 2,3 GB no remoto).
Autenticação: `gh auth` já existia em `HOME=/var/lib/openbot` (`Deivisan`),
todos clonados com `--depth 1`.

## Lacuna conhecida (do próprio repo)

O host Rust implementa o control socket (`/v1/status`, `/v1/health`,
`/v1/metrics`, `/v1/models`, `/v1/model`, `/v1/chat`, `/v1/logs`) e mantém o
agente TS intacto, **mas não implementa WebRTC signalling nem a team API** —
o transporte que o app oficial usa. Por isso `account=signed_out` e
`the remote host is not published`: painel, controle, CLI e chat local funcionam;
o app ainda precisa do host Bun (`packages/server-headless` da branch
`headless-server-mode-0850`) até esse marco ser portado.

## Modo hibrido (06/12/2026) — Rust onde rende, Bun onde o app precisa

`openbot-host-mode {rust|bun|status}` troca o host via symlink de
`/etc/openbot-headless.conf` e reinicia pelo controlador.

| Modo | Quem serve | Uso |
|---|---|---|
| `bun` (padrao) | `packages/server-headless` da branch `headless-server-mode-0850` | app oficial: WebRTC + team API + conta |
| `rust` | `openbot-headlessd` 0.0.4 | controle/CLI/chat local, 1,7 MB de RSS |

Medido no aparelho com o modo Bun:

```
account=signed_in  email=deivilsantana@outlook.com
server=DeiviCel   server_message=the phone can reach this host
host_rss_mb=340   tree_rss_mb=743
tree: /var/lib/openbot/Projetos/openbot-0850 (1605 pacotes, 4.1 GB)
```

**Shim do Electron** (obrigatorio para o host Bun): o `server-headless` importa
`src/main/*.ts`, que importa `electron`. Bun resolve `electron` do cache global,
entao o `index.js` do cache e do `node_modules` aponta para
`packages/server-headless/src/electron-stub.cjs` (originais salvos como
`index.js.electron-original`).

## SSH: so deivihome e deivicel, nos dois sentidos

`~/.ssh/config` do PC e do chroot tem exatamente dois hosts:

| Host | Endereco | Porta | Usuario | Chave |
|---|---|---|---|---|
| `deivihome` | 192.168.25.6 | 22 | deivi | `~/.ssh/deivihome_windows` (PC) / `~/.ssh/id_ed25519` (chroot) |
| `deivicel` | 192.168.25.4 (PC) / 127.0.0.1 (chroot) | 2222 | root | `~/.ssh/rodin_arch` (PC) / `~/.ssh/id_ed25519` (chroot) |

Testado: PC->cel, PC->PC, cel->PC e cel->cel. No `DevSan-Zsh`, o wrapper
`_DEV_SSH_HOSTS` foi reduzido a esses dois nomes e `ssh <nome>` vai direto para
`command ssh` (usa o config, portanto a porta 2222 do celular funciona);
`deiviwork`, `deivibook`, `vps-aws` e `deivps` foram removidos.

## Home e Projetos

- `deivi` = `/home/deivi`; o usuario dos bots `openbot` = `/var/lib/openbot`.
- A pasta `Projetos` e uma so: `/var/lib/openbot/Projetos`, com
  `/home/deivi/Projetos` apontando para ela (symlink), dono `deivi` (2000).
- Alias `Projetos='projetos'` (seletor fzf) no `aliases.zsh`.
- 17 repos clonados (raso), incluindo `openbot-0850` e `EVONIX-Kernel` (4.2 GB).
