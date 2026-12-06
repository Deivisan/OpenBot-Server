# Host Rust no rodin — implantação de 2026-12-06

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
`Pirate-Scraper`, `Prompts`, `localllm`, `openbot`, `openbot-android-server`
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
