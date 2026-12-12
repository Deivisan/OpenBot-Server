# OpenBot Server

**Transforme o celular no servidor do OpenBot — com host Go (branch `go`).** O bot roda *no aparelho*,
com o acesso que você decidir dar; você fala com ele pelo app oficial do Android — e, se quiser
um desktop, o desktop se conecta ao celular. O painel do KernelSU é **uma superfície de
controle a mais**, não o produto.

> **Self-hosted, por design.** Apesar do nome do repositório, isto **não** é nuvem nem
> serviço hospedado: o servidor do OpenBot roda **no seu próprio hardware** — seu celular,
> seu PC, um contêiner. Seu aparelho *é* o servidor e seus dados ficam nele. É
> deliberadamente diferente de consumir o servidor hospedado oficial da OpenBot; aqui o
> servidor fica nas suas mãos, sob o seu comando.

> **Nota da branch (2026-12-09):** o host Go é **o servidor** — release
> [`v0.0.1-go`](https://github.com/Deivisan/OpenBot-Server/releases/tag/v0.0.1-go), branch
> `go`. O host Bun fica como referência de protocolo em produção e rollback na branch `bun`
> (release `v0.1.0-bun`); o host Rust está arquivado como blueprint na branch `rust`. O brief
> da migração Go, as fases e o log vivo de progresso estão em
> [`docs/go-migration-prompt.md`](docs/go-migration-prompt.md); a validação no aparelho está em
> [`docs/go-validation-2026-12-09-device.md`](docs/go-validation-2026-12-09-device.md).

<p align="center">
  <img src="docs/assets/openbot-icon.png" alt="OpenBot" width="96">
</p>

[![Release](https://img.shields.io/github/v/release/Deivisan/OpenBot-Server?color=a855f7&label=release)](https://github.com/Deivisan/OpenBot-Server/releases/latest)
[![Licença](https://img.shields.io/badge/license-MIT-ec4899)](LICENSE)
[![Android](https://img.shields.io/badge/android-arm64-34d399)](https://github.com/Deivisan/OpenBot-Server)
[![Host](https://img.shields.io/badge/host-Go-00ADD8)](go/)
[![Root](https://img.shields.io/badge/root-opcional%20%C2%B7%20qualquer%20gerenciador-a855f7)](docs/access-and-control.md)
[![Landing](https://img.shields.io/badge/landing-live-22d3ee)](https://deivisan.github.io/OpenBot-Server/)

**[Landing (PT-BR)](https://deivisan.github.io/OpenBot-Server/pt-br.html) · [(EN)](https://deivisan.github.io/OpenBot-Server/) · [Arquitetura](docs/architecture.md) · [Acesso e controle](docs/access-and-control.md) · [Medições](docs/measured.md) · [Bun × Rust](docs/rust-vs-bun.md) · [Contribuindo](CONTRIBUTING.md) · [Segurança](SECURITY.md)**

**Estado: ~96% do escopo P0–P4 do brief (2026-12-09, `go@c6d1eb5` + fixes).**
O detalhamento está em [Completude](#completude) — atualizado a cada merge. A pergunta aberta é
o que "100%" significa: o escopo do brief, ou paridade total com os 294 codecs v1 dos contratos
pinados (cerca de 270 ainda na cauda longa).

---

## A ideia

O OpenBot sempre carrega o renderer de interface, mesmo numa máquina que ninguém olha. Tire
isso e o celular vira um **servidor** excelente: está sempre ligado, sempre online — e já *é*
a coisa que você quer que o bot controle.

```
        celular = servidor                          clientes
  ┌──────────────────────────────────┐      ┌────────────────────────┐
  │  host OpenBot (Go + WebRTC)      │◄────►│ app oficial no celular  │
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

## O host é Go (branch `go`)

Esta branch entrega **um** host, em Go: [`go/`](go/) (`openbot-go-hostd`). É ele que pareia com
o app, faz streaming do chat, move anexos e responde ao painel. Não há runtime Bun no caminho
do servidor nem Rust nele — o host Rust vive na branch `rust` como o blueprint contra o qual
esta migração foi revalidada, e o host Bun vive na branch `bun` como a referência em produção
e o rollback (`openbot-host-mode bun`).

| | Este host |
|---|---|
| Binário / RSS | **~31 MB arm64 · 23–28 MiB ocioso** (host Bun: ~450 MB estabilizado) |
| Transporte | websocket Signal → WebRTC answerer → auth Ed25519 → canais `rpc` / `events` / `files` |
| RPC | a superfície `http.request` do app, despachada pelo router `teamapi` |
| Controle | unix socket + `openbot-headless start\|stop\|restart\|status --json` |
| Agente | o processo externo `opencode acp`, provider `opencode` apenas — o agente é upstream, o host é nosso |
| Verificado por | `scripts/verify-go.sh` (gofmt, build, vet, testes herméticos, guarda de capabilities, cross-compile arm64) + CI (`.github/workflows/go.yml`) |

O host Bun do fork [`Deivisan/openbot`](https://github.com/Deivisan/openbot) (branch
`headless-server-mode-0850`, pin `5bf596b5ad`, v0.88.0) é **dependência pinada**: é a referência de
protocolo contra a qual este host foi escrito e o caminho de rollback
(`openbot-host-mode bun`), não um segundo produto. A regra do overlay é checada por
`scripts/check-host-sync.sh` — ele só pode adicionar arquivos, exceto dois patches
conhecidos de duas linhas no browser (`src/backend/browser-cdp.ts`,
`src/backend/browser-host.ts`) e o changelog deles, até subirem para o upstream; qualquer
outro arquivo do upstream editado falha a checagem.

## Completude

As porcentagens são a fatia do escopo P0–P4 do brief que este host implementa hoje — não a
fatia da superfície completa do app. Os números duros por trás delas: **o host anuncia 257
capabilities sem conta e 266 com conta assinada** (gate `--full` verde, 2026-12-12),
contra um denominador de **294 codecs** de modo servidor (os 7 codecs exclusivos do Electron
ficam de fora e estão itemizados em
[`docs/go-parity-inventory.md`](docs/go-parity-inventory.md)); a régua de paridade é `p9`
**124/135 (91,9%)** e `p10` **177/194 (91,2%)**. Uma capability só é anunciada quando existe
um produtor real por trás dela; sem produtor, o host responde honestamente (400/404/vazio) e
o inventário registra. O brief completo e o log vivo de progresso estão em
[`docs/go-migration-prompt.md`](docs/go-migration-prompt.md); as medições no aparelho estão em
[`docs/go-validation-2026-12-09-device.md`](docs/go-validation-2026-12-09-device.md).

| Área | Pronto |
|---|---|
| Transporte — Signal, WebRTC, auth Ed25519, RPC, `events`, `files` | ~100% (brief) |
| Chat do dia a dia — histórico/paginação, streaming, parar, retry, lido, fila | ~95% (brief) |
| Anexos — upload 100 MiB, download em chunks, preview, apagar | ~90% (brief) |
| Agentes — criar/editar/apagar, modelo, memórias, rotinas + agendador, pins, threads, pastas, session settings, limites | ~95% (brief) |
| Sidebar e estado de UI — pastas, pins, cores, agentes ocultos, níveis de notificação | ~100% (brief) |
| Busca, reações, apagar mensagem, mensagens fixadas, "novo chat" | ~95% (brief) |
| Threads / tarefas / fila — branches, paginação de arquivadas, tarefa iniciar/enviar/parar/fechar, fila→tarefa | ~90% (brief; 15 bugs de superfície de agentes auditados em 2026-12-09, 2 corrigidos — ver as issues) |
| Config do servidor — uso, métricas da máquina, fuso, armazenamento, cache/compactação, processos em background | ~90% (brief) |
| Messaging — ingress Slack/Discord/Telegram, transporte, arquivos, aprovações, tools MCP (`messaging_post`, `messaging_list_places`, `messaging_history`, `messaging_remember`, `messaging_forget_memory`) | ~95% (brief; link do WhatsApp ainda 400 honesto) |
| Canais, voz, navegador, desktop remoto | ~5% |
| **Geral — dump de modo servidor (sem conta)** | **257 capabilities** |
| **Geral — com conta assinada** | **266 capabilities** |
| **Geral — régua de paridade** | **p9 124/135 (91,9%) · p10 179/196 (91,3%)** |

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
| **Host** | unix socket + `/v1/status` JSON + o protocolo do app | o host Go deste repo (branch `go`); Rust é o blueprint arquivado (branch `rust`), Bun é o host em produção (branch `bun`) |
| **Modelo** | config de provider do agente | qualquer provider/modelo |
| **Clientes** | protocolo OpenBot (v9/v10) | app oficial, app desktop, outro celular, CLI |

O host Go é **o servidor** (branch `go`, release `v0.0.1-go`); o Bun fica como referência de
protocolo e rollback (`openbot-host-mode bun`).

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
(cd module && zip -r ../OpenBot-Server.zip . -x '.*')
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
openbot-host-mode go       # o host Go é o servidor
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
| RSS do host Rust (ocioso) | **~5 MB** (host Bun: 237 MB) — branch Rust, blueprint arquivado |
| RSS do host Go (ocioso) | **17,6 MiB estabilizado** (host Bun: ~450 MB estabilizado) — medido em 2026-12-08, `scripts/ram-idle-sample.sh` |
| RSS da árvore (com o agente) | 686–883 MB, oscilando, sem vazamento (threads 21→13, fds 32–41→32) |
| CPU ociosa | 0,1–0,5 % de 8 núcleos |
| RAM livre no aparelho | 423 MB → 2,85 GB depois de liberar caches |

Testado em: **POCO X7 Pro 5G** (`2412DPC0AG`, `rodin`) · Dimensity 8400-Ultra · 12 GB ·
Android 17 · KernelSU Next · chroot Arch Linux ARM · Bun 1.4.5. Outros roots/runtimes devem
funcionar igual — os contratos são shell + socket, nada específico de fabricante.

## O que ainda não funciona

Lista honesta; cada item é rota ou canal ausente, não bug. A fila priorizada, com as rotas
e o esforço de cada item, está em [ROADMAP.md](ROADMAP.md) e na auditoria de bugs de
superfície de agentes de 2026-12-09 (ver as issues com o selo `go`).

- **Link do WhatsApp** — 400 honesto, ainda sem runtime Baileys.
- **Voz live / Codex** — removido do escopo pelo dono (2026-12-08): o endpoint realtime do
  Codex responde 404 para esta conta. As quatro rotas respondem 400 honesto, como o Bun com
  a flag desligada. Provider é só `opencode`.
- **Cauda longa — ~270 dos 294 codecs v1** — admin/host, memórias, pastas, limites,
  instruções, modelos de backup, canais, desktop/navegador, CRM/email/workflows/credits/
  mailbox. Se "100%" significa o escopo P0–P4 do brief ou paridade total de codecs é uma
  pergunta de escopo aberta para o dono.
- **Fixture do Bun / turno real no aparelho** — a prova de compatibilidade de dados contra
  bytes reais do Bun ainda está pendente; nenhum deploy ou restart do aparelho acontece daqui.
- **Bugs de superfície de agentes (auditados em 2026-12-09)** — 15 encontrados, 2 corrigidos;
  o resto está nas issues, do pior para o melhor: `closeTask` não para o turno em execução,
  `agent-tasks/list` com limite fixo 1 (Bun: 4), `queuedMessages` sempre vazio,
  `agents-changed` nunca emitido, queue list na task errada, `PromoteQueued` falhando para
  entrega só-com-anexos.
- **Desktop remoto / canal `desktop`** — host headless não tem tela para compartilhar, e a
  capability não é anunciada, então o app esconde a tela.
- **Controle de navegador** — o host expõe lista de abas vazia e não anuncia `browser-control`.
- **Extras de rotina e miúdos de chat** — flows/results/run-command de rotina, plan cards e
  detalhes de UI da fila já são servidos; regras de notificação ainda faltam (só fazem
  sentido com push).
- **Rotação de chave do host e transferência de instância** — a rotação está bloqueada na
  decisão do keystore, e a transferência (`apply` é destrutivo) precisa da decisão do dono;
  ambos ficam sem anúncio até lá.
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
- **Arch Linux ARM**, **Go**, **Rust**, **Bun**, **Docker/Podman**, **Termux** — os runtimes.
- Implementação e testes: **DeiviCel** ([@Deivisan](https://github.com/Deivisan)).

Sem vínculo com os mantenedores do OpenBot.

## Licença

MIT — veja [LICENSE](LICENSE). O OpenBot upstream mantém a própria licença; a arte oficial é
usada para identificação, não é relicenciada.
