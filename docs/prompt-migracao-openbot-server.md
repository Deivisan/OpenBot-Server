# Prompt — migração do OpenBot para o OpenBot-Server (rodin)

> **Snapshot — not a living document.** 2026-12-07 migration prompt. Statements here were true
> (or believed) at that date/commit and may be superseded. Current state:
> [`README.md`](README.md) index in `docs/` (living vs snapshot), root
> `README.md`, `ROADMAP.md`, `CHANGELOG.md` Unreleased.


> Cole o bloco abaixo no `opencode` CLI, rodando como root no chroot Arch do rodin
> (`arch-enter`). Ele foi escrito para um agente que **não** tem o contexto desta conversa.

---

## Missão

Consolidar o OpenBot no repo `Deivisan/OpenBot-Server` e atualizar o que já está rodando
no aparelho sem perder uso: módulo KSU, controller, host Bun e (opcional) host Rust.
Trabalhe em etapas, medindo e verificando cada uma; nunca deixe dois hosts no mesmo
`control.sock`.

## Fatos verificados em 2026-12-07 (não redescubra, confirme)

| Item | Valor |
|---|---|
| Produto | `Deivisan/OpenBot-Server`, branch `master`, clone local em `/var/lib/openbot/Projetos/openbot-android-server` |
| Módulo instalado | `/data/adb/modules/OpenBot` = no chroot `/mnt/data-android/adb/modules/OpenBot`, `0.0.3` |
| Controller instalado | `/usr/local/bin/openbot-headless` (versão antiga, 112 linhas atrás do repo) |
| Host em uso | Bun, `WORKDIR=/var/lib/openbot/Projetos/openbot-0850`, branch `headless-server-mode-0850` |
| Fork no remoto | `origin/headless-server-mode-0850` rebaseado: local está 6913 atrás e 2 "à frente" (os 2 commits antigos, pré-rebase) |
| Config | `/etc/openbot-headless.conf` → symlink para `/etc/openbot-headless-bun.conf` |
| Bug vivo | `OPENBOT_HEADLESS_MODEL=...` nessa config faz o host reescrever o modelo do primeiro agente a cada boot |
| Rust | binário `0.0.4` em `/usr/local/bin/openbot-headlessd`; falta `/etc/openbot-headless-rust.conf` |
| Clone obsoleto | `~/Projetos/openbot` (branch `main`, 382 MB) — não é o host em uso |
| Backups | `/mnt/data-android/adb/openbot/backups/2026-12-07-pre-module-update/` (módulo, conf, controller, DB, bundle do fork) |

Alterações locais ainda não commitadas no repo do produto: `bun/openbot-headless` (comando
`update`), `module/module.prop` (0.0.3), `docs/auditoria-acp-host-2026-12-07.md` (untracked).

## Regras

- Antes de qualquer escrita: novo backup com data em `backups/` (módulo, conf, DB, `git bundle`).
- `WORKDIR` sujo nunca é atualizado à força; alteração local se preserva primeiro.
- Um host por vez: `openbot-headless stop` antes de trocar modo/host.
- Não reboote no meio: só quando tudo estiver verde e o painel responder.
- Deletar repo ou arquivo de dados: **peça confirmação ao dono**, com o que sai e o que fica.
- Interface e mensagens em PT-BR; código, commits e `docs/*.md` do repo em inglês.

## Etapa 1 — repositório único

```sh
cd /var/lib/openbot/Projetos
git -C openbot-android-server status --porcelain        # espera só docs/auditoria… untracked
mv openbot-android-server OpenBot-Server
cd OpenBot-Server
git remote -v                                            # Deivisan/OpenBot-Server, master
scripts/verify-headless.sh                               # gates de PC
```

Aceite: diretório `OpenBot-Server`, branch `master`, `VERIFY PASS`.

Decisão sobre o fork (é dependência pinada, não segundo produto — ver `docs/REPOS.md`):

- manter **um** clone do fork, o que está em uso (`openbot-0850`);
- o clone `~/Projetos/openbot` (branch `main`) é o candidato a remoção — **peça ok**;
- se remover, antes: `git -C openbot-0850 bundle create ...` já existe em backups.

## Etapa 2 — controller novo (habilita atualização do host)

```sh
cd /var/lib/openbot/Projetos/OpenBot-Server
sh rust/openbot-headlessd/install.sh      # instala o controller novo com .bak automático
openbot-headless status --json            # tem stale, remote_signal, remote_peers, loopback
openbot-headless update --check           # só lê o remoto; não altera nada
```

Aceite: JSON válido, `stale` presente, `--check` mostra à frente/atrás.

## Etapa 3 — tirar o modelo forçado

```sh
cp -a /etc/openbot-headless-bun.conf /etc/openbot-headless-bun.conf.bak
sed -i '/^OPENBOT_HEADLESS_MODEL=/d' /etc/openbot-headless-bun.conf
grep -n MODEL /etc/openbot-headless-bun.conf || echo "sem modelo fixado"
```

Depois, decidir com o dono qual modelo o agente `agent-00d5f73e…` (primeiro da lista) deve
usar — ele foi reescrito para `nvidia/nvidia/nemotron-…` em todo boot. Não escolha sozinho.

Aceite: um restart não muda mais o modelo de nenhum agente.

## Etapa 4 — atualizar o host Bun

```sh
openbot-headless update --reset     # descarta os 2 commits pré-rebase e segue o remoto
openbot-headless status --json
```

Antes do `--reset`, confirme que a árvore está limpa e que os 2 commits "à frente" são
antigos: `git -C /var/lib/openbot/Projetos/openbot-0850 log --oneline origin/headless-server-mode-0850..HEAD`.
O comando reinicia o host, espera subir e **reverte sozinho** (`git reset --hard` no commit
anterior + restart) se o host não subir em 30 s; depois espera a socket responder.

Aceite: `running=1`, `phase=online`, e `git log -1` igual ao remoto.

## Etapa 5 — módulo KSU

Já aplicados no aparelho: `bin/openbotctl`, `webroot/index.html`, `module.prop` (0.0.3).
Se precisar reaplicar de outro clone:

```sh
M=/var/lib/openbot/Projetos/OpenBot-Server/module
D=/mnt/data-android/adb/modules/OpenBot
cp -a "$M/bin/openbotctl" "$D/bin/openbotctl"
cp -a "$M/webroot/index.html" "$D/webroot/index.html"
cp -a "$M/module.prop" "$D/module.prop"
md5sum "$M/bin/openbotctl" "$D/bin/openbotctl"    # iguais
```

`service.sh` e `post-fs-data.sh` não mudaram; não é preciso reboot para o painel/ctl novos.
Aceite: painel abre, mostra versão 0.0.3, e `openbotctl status --json` responde
`running":"1"` também com `ARCH_ROOT=/nonexistent`.

## Etapa 6 — host Rust (opcional, não é o modo em uso)

```sh
cd /var/lib/openbot/Projetos/OpenBot-Server/rust/openbot-headlessd
cargo build --release --offline || cargo build --release
sh tests/smoke.sh && sh tests/acp.sh && OPENBOT_HEADLESS_ACP_BIN=$(command -v opencode) sh tests/e2e-agent.sh
sh install.sh
cp /etc/openbot-headless-bun.conf /etc/openbot-headless-rust.conf
# editar o rust.conf: HOST_BIN=/usr/local/bin/openbot-headlessd, HOST_MATCH=openbot-headlessd,
# WORKDIR=/var/lib/openbot/Projetos (sem subpasta do fork)
openbot-host-mode status
```

Só troque com `openbot-host-mode rust` se o dono pedir; para voltar, `openbot-host-mode bun`.
Aceite no modo rust: `host_impl=rust`, `/v1/chat` responde, `status --json` sem `stale`.

## Etapa 7 — fechar

```sh
scripts/verify-headless.sh
cd /var/lib/openbot/Projetos/OpenBot-Server && git status
```

- Commits atômicos (`fix(controller):`, `chore(module):`, `docs:`) só **depois** dos gates;
  terminando a mensagem com `Co-authored-by: OpenBot <335604065+openbotgit[bot]@users.noreply.github.com>`.
- Push liberado em docs/contexto, mas confirme antes de qualquer push no produto.
- Relate: versão do módulo, commit do host, RSS do host e onde ficou o backup.

## O que NÃO fazer

- Não rodar `update` com árvore suja nem sem backup do bundle.
- Não apagar `~/Projetos/openbot`, nem bancos/logs, sem ok explícito do dono.
- Não subir dois hosts (Bun e Rust) ao mesmo tempo no mesmo `control.sock`.
- Não mexer no bridge WebRTC nem no app mobile nesta migração (issue #9 é outro trabalho).
- Não "consertar" `snapshots`/`lsp`/`formatter` do opencode: neste cenário já estão neutros.
