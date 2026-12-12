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

**[Landing (PT-BR)](https://deivisan.github.io/OpenBot-Server/pt-br.html) · [(EN)](https://deivisan.github.io/OpenBot-Server/) · [Arquitetura](docs/architecture.md) · [Acesso e controle](docs/access-and-control.md) · [Medições](docs/measured.md) · [Bun × Rust](docs/rust-vs-bun.md) · [Contribuindo](CONTRIBUTING.md) · [Segurança](SECURITY.md)**

**Estado: 135 capabilities anunciadas em `GET /v1/compatibility` (guard PASS,
135 capabilities / 248 rotas, 2026-12-12).** 38 rotas de contrato da release
oficial v0.88.0 (41 do `main` upstream) não têm braço de dispatch Rust e ficam
desanunciadas. Os gates locais do PC passaram em 2026-12-12: **723 testes
release**, Clippy, e2e remoto com **463 extras**, e smoke + ACP AArch64
musl/GNU sob QEMU; o decoder oficial aceita a lista explícita sem expansão de
baseline. O GitHub Actions remoto não foi reexecutado. Versão de referência:
**0.0.5** (workspace Cargo, `module/module.prop` e o bundle AArch64 local);
os binários publicados continuam 0.0.4. **O binário AArch64 final já rodou no
celular em runtime isolado** (4.836 KiB PSS, host Go intacto); falta o gate do
app oficial, rádio, Doze e reboot — veja
[`docs/android-arm64-validation.md`](docs/android-arm64-validation.md) e o
handoff pronto [`docs/android-astra-handoff.md`](docs/android-astra-handoff.md).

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

## O host desta branch é 100% Rust

Esta branch entrega o host Rust: [`rust/openbot-headlessd`](rust/openbot-headlessd).
É ele que pareia com o app, faz streaming do chat, move anexos e responde ao painel. Não há
runtime Bun no caminho do servidor.

**Hosts e branches (2026-12-11).** Esta branch (`rust`) carrega o host Rust,
o host de referência desta árvore. Não é a única implementação do projeto: o
host Bun vive no fork pinado (referência de protocolo e rollback,
`openbot-host-mode bun`) e um host Go separado existe na branch divergente
`go` — não está nesta árvore, não foi mergeado e não há decisão de
merge/arquivamento registrada; o desenvolvimento dele foi pausado pelo dono em
2026-12-09, com foco em `rust`. O repositório tem várias branches (`master`,
`rust`, `go`, `bun`, `main`, branches de tópico); nenhum doc deve afirmar uma
branch única `master`. Estado do CI, honestamente: no GitHub Actions só 3 de
8 crates Rust (core, queue, signal) foram confirmados verdes por partes; o
`cargo check` do review do Claude cobriu 6 de 8; a **revisão local de
2026-12-12** rodou a suíte completa (723 testes), Clippy, o e2e remoto e
smoke + ACP AArch64 musl/GNU verdes no PC do dono. O Actions remoto não foi
reexecutado, então nenhum gate remoto é afirmado verde para este commit. Ver
[`docs/README.md`](docs/README.md) (docs vivos vs snapshots).

| | Este host |
|---|---|
| Binário / RSS | **AArch64 musl estático: 14.401.880 B** (`91b59144…337a3`); GNU/glibc: 15.162.496 B; x86_64 release: 17.423.232 B. PSS do host medido no PC com ACP **falso**: 9,5 MiB ocioso, 16,9 MiB durante um turno, 9,9 MiB após o reaper de 900 s. O agente OpenCode real é mais pesado e **não** foi medido no celular (ver `docs/measured.md`) |
| Transporte | websocket Signal → WebRTC answerer → auth Ed25519 → canais `rpc` / `events` / `files` |
| RPC | a superfície `http.request` do app, despachada em `src/rpc.rs` |
| Controle | unix socket + `openbot-headless start\|stop\|restart\|status --json` |
| Agente | o processo externo `opencode acp` — o agente é upstream, o host é nosso |
| Verificado por | `scripts/verify-headless.sh` (build, testes, contrato, ACP, e2e remoto offline) mais a suíte de 2026-12-12: 723 testes release, Clippy, 463 extras do e2e, smoke + ACP ARM64 musl/GNU. Local verde; CI remoto não reexecutado; gate do celular pendente (`docs/android-astra-handoff.md`) |

O host Bun do fork [`Deivisan/openbot`](https://github.com/Deivisan/openbot) (branch
`headless-server-mode-0850`) é **dependência pinada**: é a referência de protocolo contra a qual
este host foi escrito e o caminho de rollback (`openbot-host-mode bun`), não um segundo produto.
A regra do overlay é checada por `scripts/check-host-sync.sh` — ele só pode adicionar arquivos.

## Completude

Só números medidos — nenhuma porcentagem de uso diário / todas as telas é mais
publicada (ver [Números superados](#números-superados)). Recontagem atual:
2026-12-12 contra os contratos oficiais `v0.88.0` (e `upstream/main`):
**135 anunciadas**, guard PASS 135/248; **38 de 609** rotas de contrato (41 de
610 no main) não têm braço de dispatch Rust e ficam desanunciadas. Os números
antigos 570/587 e 191/195 foram medidos em 2026-12-11 no `0cfe876` contra o
fork pinado, antes das correções de wire; ficam como histórico datado, não como
medida atual.

Método: o array `capabilities` é contado direto em
`rust/openbot-headlessd/crates/openbot-rpc/src/rpc.rs` (handler de
`GET /v1/compatibility`); os arms do dispatch são contados com a mesma leitura
de match arms do `scripts/check-capability-routes.py`, aplicada a
`dispatch_part1`–`4` (`dispatch_http` não tem arms próprios — tenta as quatro
partes em ordem); as rotas de contrato vêm do `packages/contracts/src` oficial.
Uma capability só é anunciada quando todas as rotas dela existem.

| Medida | Contagem |
|---|---|
| Capabilities anunciadas em `GET /v1/compatibility` | **135** (2026-12-12) — 122 nomes terminados em `-v1` + 13 sem `-v1` (10 markers — `media-`, `eml-`, `zip-`, `mp4-`, `svg-`, `any-file-attachments`, `conversation-pagination`, `agent-runtime-snapshots`, `conversation-unread`, `agent-activity` — mais `local-providers`, `local-providers-v2`, `local-providers-v3`). Guard PASS (135 capabilities, 248 rotas). Foi 134 após a fase 2 e 147 antes |
| Arms do dispatch (`dispatch_part1`–`4`) | **716** pares (método, path-template) lidos pelo guard; 135 capabilities anunciadas |
| Rotas de contrato com braço de dispatch | **571 / 609** pares distintos (método, template) da `v0.88.0` oficial (**93,8%**); **38 sem**. No `main`: 569 / 610 (41 sem). Casamento estrutural apenas — não prova payload nem produtor |
| Codecs v1 totalmente despachados | **191 / 195** com rotas de contrato atribuídas (**97,9%**) — última recontagem em 2026-12-11 no `0cfe876`, não refeita |
| Cobertura útil | ~50–55% — estimativa de 2026-12-08, não remedida; a contagem acima conta rotas honest-400/empty-shape como atendidas, então não é cobertura útil |
| Suíte local (PC) | **723** testes release, Clippy `-D warnings`, e2e remoto **463** extras, smoke + ACP AArch64 musl/GNU sob QEMU (2026-12-12) |
| Gate do celular | **pendente** — a única validação não feita; procedimento e prompt em [`docs/android-astra-handoff.md`](docs/android-astra-handoff.md) |

O que falta está em [O que ainda não funciona](#o-que-ainda-não-funciona); uma capability só é
anunciada em `GET /v1/compatibility` quando a rota por trás existe, então o app esconde o que
este host não faz em vez de falhar na cara do usuário.

### Números superados

Aposentados em 2026-12-10, mantidos aqui para não reescrever o histórico em silêncio:

- **"85% do uso diário / 63% de todas as telas"** (antigo cabeçalho) e **"~90% / ~75%"**
  (antiga tabela de Completude, 2026-12-08), incluindo as porcentagens por área
  (Transporte 90%, chat 95%, anexos 85%, agentes 94%, sidebar/UI 100%,
  busca 99%, threads/tarefas ~95%, config do servidor ~90%, canais/voz/navegador/
  desktop 5%): **sem medição reproduzível** — estimativas, aposentadas, não
  substituídas por novas porcentagens. As contagens medidas acima são o substituto.
- **"118 capabilities"** (antigo cabeçalho/tabela, 2026-12-08): desatualizado — a
  contagem já era **135** na auditoria de 2026-12-08; 118 é anterior à migração
  Rust 100%, que trouxe providers/MCP/skills admin e host admin.
- **Números da auditoria de 2026-12-08, mantidos como histórico: 526/749 rotas
  (70,2%), 146/294 codecs (49,7%).** O numerador **146 se reproduziu exatamente**
  no HEAD `bea0a5a` (recontagem de 2026-12-10) e é **191** neste HEAD; os
  denominadores **749 e 294 nunca se reproduziram** com o método do próprio guard
  do repo (nesta recontagem: 587 rotas distintas de contrato, 195 codecs v1 com
  rotas atribuídas — ver `AGENTS.md`). O denominador antigo **274** contava 79
  capabilities sem rota de contrato parseada; o método do guard atribui rotas a
  195 codecs v1. Ficam como números da auditoria, não como medição atual, até uma
  auditoria derivá-los de novo.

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
- **Tudo que é publicado para usuários é em inglês.** Código, comentários, mensagens de commit,
  issues, pull requests, release notes, `CHANGELOG.md`, este README e os docs vivos de
  referência (lista em `docs/README.md`). Docs internos de operação/handoff/auditoria podem
  ser PT-BR (são para o dono) — essa é a política, não drift. Os espelhos andam juntos:
  [`README.pt-BR.md`](README.pt-BR.md), [`docs/pt-br.html`](docs/pt-br.html),
  [`module/README.pt-BR.md`](module/README.pt-BR.md).

Toda string nova de interface nasce com tradução em inglês na tabela `I18N` do painel.

## Instalação (o host Rust)

A instalação abaixo compila e instala o **host Rust desta branch**.
Pré-requisitos: toolchain Rust (pin em `rust-toolchain.toml`), compilador C
(`cc` — o SQLite embutido do `rusqlite` compila de C), `git` e o agente ACP
externo (`opencode`). Ordem completa de build/validação, com pin de commit:
[`docs/compile-handoff.md`](docs/compile-handoff.md).

### A. Celular como servidor, com painel

Há dois artefatos: o ZIP do KernelSU (painel) e o pacote do chroot (host +
controller). Para empacotar localmente, veja
[`docs/android-arm64-validation.md`](docs/android-arm64-validation.md).

```sh
# no PC, com o binário AArch64 já compilado
sh scripts/package-android.sh rust/openbot-headlessd/target/aarch64-unknown-linux-musl/release/openbot-headlessd ./dist
# dentro do chroot Arch (como root)
tar -xzf openbot-server-0.0.5-android-aarch64.tar.gz
cd openbot-server-0.0.5-android-aarch64 && sh install.sh   # daemon + controller + seletor
openbot-host-mode status
openbot-headless start
openbot-headless status --json
# instale o ZIP do KernelSU separadamente (pelo gerenciador de módulos)
sh /data/adb/modules/OpenBot/bin/openui.sh
```

Ou compile no chroot:

```sh
git clone -b rust https://github.com/Deivisan/OpenBot-Server
cd OpenBot-Server
(cd rust/openbot-headlessd && cargo build --release && sudo sh install.sh)
openbot-headless start
openbot-headless status --json
(cd module && zip -r ../OpenBot-Android-Server.zip . -x '.*')
```

Se o celular já tem um `openbot-host-mode` **que conhece `go`** (o caso do
DeiviCel), não rode o `install.sh` do tarball: ele sobrescreveria o script com a
versão da branch Rust, que não conhece `go`. Copie só `openbot-headlessd` e
`openbot-headless` e mantenha o host-mode instalado — veja
[`docs/android-astra-handoff.md`](docs/android-astra-handoff.md).

### B. Celular/desktop como servidor, sem painel

```sh
git clone -b rust https://github.com/Deivisan/OpenBot-Server
cd OpenBot-Server
(cd rust/openbot-headlessd && cargo build --release && sudo sh install.sh)
openbot-headless start
openbot-headless status --json
```

### C. Container / Termux (caminhos legados do host Bun — não é o host Rust)

`container/` e `termux/` são anteriores ao host Rust e rodam o host Bun do
layout antigo; **não** instalam o `openbot-headlessd`. Ficam só como
rollback/referência.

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
| RSS do host Rust (ocioso) | **5 MB no host pequeno inicial (2026-12-06); o host atual não foi medido neste celular.** PSS no PC com ACP falso em 2026-12-12: 9,5 MiB ocioso, 16,9 MiB num turno. A corrida com agente real no celular é o gate pendente (host Bun: 237 MB então) |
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
- **Extras de rotina e miúdos de chat** — flows/results/run-command de rotina, plan cards e
  detalhes de UI da fila já são servidos; regras de notificação também são servidas
  (4 rotas), mas não anunciadas — só fazem sentido com push, e este host ainda não
  tem remetente de push.
- **Rotação de chave do host e transferência de instância** — a rotação está bloqueada na
  decisão do keystore, e a transferência (`apply` é destrutivo) precisa da decisão do dono;
  ambos ficam sem anúncio até lá.
- **Voz (live)** — as rotas existem, mas respondem honest 400 (sem voice engine,
  sem caminho de áudio); a conta de live voice é sempre nula. Nenhuma capability
  de voz é anunciada. Side questions são reais e anunciadas (`side-question-v1` +
  `side-question-threads-v1`: processo de agente descartável sem ferramentas
  responde fora da sessão), assim como a compactação de contexto
  (`context-compact-v1`, rotação de handoff no host).
- **Agent waits** — list/cancel de `agent-waits-v1` são atendidos mas não
  anunciados: uma espera só é aberta pela ferramenta `openbot.await_event` do
  agente, que este host não expõe — não há produtor.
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
